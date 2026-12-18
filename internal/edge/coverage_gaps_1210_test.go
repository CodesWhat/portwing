// SPDX-License-Identifier: MIT

package edge

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"github.com/codeswhat/portwing/internal/adapter"
	"github.com/codeswhat/portwing/internal/config"
	"github.com/codeswhat/portwing/internal/protocol"
)

// deadlineFailConn is a net.Conn whose SetReadDeadline fails once armed, so a
// test can let the handshake finish and then break the read-deadline re-arm.
type deadlineFailConn struct {
	net.Conn
	armed atomic.Bool
}

func (c *deadlineFailConn) SetReadDeadline(t time.Time) error {
	if c.armed.Load() {
		return errors.New("set read deadline refused")
	}
	return c.Conn.SetReadDeadline(t)
}

// newWSPairWrapped is newWSPair with the agent's TCP conn wrapped in a
// deadlineFailConn, which is returned unarmed.
func newWSPairWrapped(t *testing.T) (agent, ctrl *websocket.Conn, wrapped *deadlineFailConn) {
	t.Helper()

	upgrader := websocket.Upgrader{}
	srvCh := make(chan *websocket.Conn, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		srvCh <- c
	}))
	t.Cleanup(srv.Close)

	dialer := websocket.Dialer{
		NetDialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			nc, err := (&net.Dialer{}).DialContext(ctx, network, addr)
			if err != nil {
				return nil, err
			}
			wrapped = &deadlineFailConn{Conn: nc}
			return wrapped, nil
		},
	}
	agent, resp, err := dialer.Dial("ws"+strings.TrimPrefix(srv.URL, "http"), nil)
	if resp != nil {
		_ = resp.Body.Close()
	}
	if err != nil {
		t.Fatalf("dial controller: %v", err)
	}
	select {
	case ctrl = <-srvCh:
	case <-time.After(readTimeout):
		t.Fatal("controller never upgraded the connection")
	}
	t.Cleanup(func() {
		_ = agent.Close()
		_ = ctrl.Close()
	})
	return agent, ctrl, wrapped
}

func TestReadPumpFailsWhenReadDeadlineCannotBeRearmed(t *testing.T) {
	t.Parallel()

	c, _ := newHandshakeTestClient(t)
	c.cfg.HeartbeatInterval = 30
	c.adapter = &fakeAdapter{}
	agent, ctrl, wrapped := newWSPairWrapped(t)
	c.connMu.Lock()
	c.conn = agent
	c.connMu.Unlock()
	wrapped.armed.Store(true)

	sendEnvelope(t, ctrl, protocol.TypePing, protocol.PingMessage{Timestamp: 1})

	errCh := make(chan error, 1)
	go func() { errCh <- c.readPump(context.Background()) }()
	select {
	case err := <-errCh:
		if err == nil || !strings.Contains(err.Error(), "resetting read deadline") {
			t.Fatalf("readPump error = %v, want resetting read deadline", err)
		}
	case <-time.After(readTimeout):
		t.Fatal("readPump did not return after the deadline re-arm failed")
	}
}

// cancelOnMessageAdapter cancels the pump context from inside HandleMessage, so
// the read loop sees a cancelled context at the top of its next iteration.
type cancelOnMessageAdapter struct {
	fakeAdapter
	cancel context.CancelFunc
}

func (a *cancelOnMessageAdapter) HandleMessage(_ context.Context, _ adapter.MessageSender, _ string, _ json.RawMessage) bool {
	a.cancel()
	return true
}

func TestReadPumpReturnsContextErrorBetweenMessages(t *testing.T) {
	t.Parallel()

	c, ctrl := newTestClient(t)
	c.cfg.HeartbeatInterval = 30
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	c.adapter = &cancelOnMessageAdapter{cancel: cancel}

	sendEnvelope(t, ctrl, "test.custom", map[string]string{"k": "v"})

	errCh := make(chan error, 1)
	go func() { errCh <- c.readPump(ctx) }()
	select {
	case err := <-errCh:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("readPump error = %v, want context.Canceled", err)
		}
	case <-time.After(readTimeout):
		t.Fatal("readPump kept reading after its context was cancelled")
	}
}

// slotCancelAdapter refreshes under the inventory slot, cancelling the pump
// context before it hands its diff to notify, as a shutdown mid-refresh would.
type slotCancelAdapter struct {
	fakeAdapter
	cancel    context.CancelFunc
	refreshed chan struct{}
	notified  atomic.Bool
}

func (a *slotCancelAdapter) RefreshContainersThen(_ context.Context, notify func(added, updated, removed []adapter.Container)) error {
	a.cancel()
	notify(nil, nil, nil)
	close(a.refreshed)
	return errors.New("refresh interrupted")
}

func (a *slotCancelAdapter) OnContainerRefresh(_ context.Context, _ adapter.MessageSender, _, _, _ []adapter.Container) error {
	a.notified.Store(true)
	return nil
}

func TestWritePumpSkipsNotifyAfterShutdownDuringSlotRefresh(t *testing.T) {
	t.Parallel()

	c, _ := newTestClient(t)
	wc := newWireClient(t, &config.Config{SkipDFCollection: true})
	c.collector = wc.collector
	c.cfg.HeartbeatInterval = 999
	c.cfg.DDPollInterval = 999
	c.welcomePollInterval = 1

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	a := &slotCancelAdapter{fakeAdapter: fakeAdapter{pollInterval: 999}, cancel: cancel, refreshed: make(chan struct{})}
	c.adapter = a

	done := make(chan struct{})
	go func() { defer close(done); c.writePump(ctx) }()

	select {
	case <-a.refreshed:
	case <-time.After(10 * time.Second):
		t.Fatal("poll tick never reached RefreshContainersThen")
	}
	select {
	case <-done:
	case <-time.After(readTimeout):
		t.Fatal("writePump did not stop after shutdown during a slot refresh")
	}
	if a.notified.Load() {
		t.Error("OnContainerRefresh ran after the context was cancelled")
	}
}

// pingBlockDocker holds every readiness ping until release closes, which keeps
// an HTTP request in flight on the health server.
type pingBlockDocker struct {
	*fakeDocker
	entered chan struct{}
	release chan struct{}
	once    sync.Once
}

func (p *pingBlockDocker) Ping(context.Context) error {
	p.once.Do(func() { close(p.entered) })
	<-p.release
	return nil
}

// Run's health-server shutdown has a fixed five second budget; a request still
// in flight when it expires makes Shutdown fail, which Run only logs.
func TestRunLogsHealthServerShutdownTimeout(t *testing.T) {
	// Deliberately NOT t.Parallel(): captures the process-global slog default.

	cfg := &config.Config{
		DrydockURL:        "http://127.0.0.1:1",
		HeartbeatInterval: 30,
		WelcomeTimeout:    5,
		ReconnectDelay:    1,
		MaxReconnectDelay: 60,
		DDPollInterval:    300,
		BindAddress:       "127.0.0.1",
		Port:              "0",
		SkipDFCollection:  true,
	}
	c := newWireClient(t, cfg)
	blocker := &pingBlockDocker{fakeDocker: &fakeDocker{}, entered: make(chan struct{}), release: make(chan struct{})}
	c.dockerClient = blocker

	logBuf := &syncBuffer{}
	oldLogger := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(logBuf, nil)))
	defer slog.SetDefault(oldLogger)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	runErr := make(chan error, 1)
	go func() { runErr <- c.Run(ctx) }()

	base := waitForHealthServer(t, c, "/health")
	readyURL := strings.TrimSuffix(base, "/health") + "/ready"
	reqDone := make(chan struct{})
	go func() {
		defer close(reqDone)
		//nolint:noctx,bodyclose
		resp, err := http.Get(readyURL) //nolint:gosec
		if err == nil {
			_ = resp.Body.Close()
		}
	}()
	select {
	case <-blocker.entered:
	case <-time.After(readTimeout):
		t.Fatal("readiness request never reached the docker ping")
	}

	cancel()
	select {
	case err := <-runErr:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("Run error = %v, want context.Canceled", err)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("Run did not return after cancel")
	}
	close(blocker.release)
	<-reqDone

	if !strings.Contains(logBuf.String(), "health server shutdown error") {
		t.Errorf("log missing health server shutdown error:\n%s", logBuf.String())
	}
}

func TestEnqueueRejectsAFullChannelAndReleasesItsBytes(t *testing.T) {
	t.Parallel()

	ch := make(chan protocol.Envelope, 1)
	state := &outboundQueueState{}
	env := protocol.Envelope{Type: protocol.TypePong, Data: json.RawMessage(`{}`)}
	if got := state.enqueue(ch, env); got != outboundEnqueued {
		t.Fatalf("first enqueue = %d, want outboundEnqueued", got)
	}
	state.mu.Lock()
	reserved := state.bytes
	state.mu.Unlock()

	if got := state.enqueue(ch, env); got != outboundFrameLimitExceeded {
		t.Fatalf("enqueue into a full channel = %d, want outboundFrameLimitExceeded", got)
	}
	state.mu.Lock()
	after := state.bytes
	state.mu.Unlock()
	if after != reserved {
		t.Errorf("reserved bytes = %d after a rejected enqueue, want %d", after, reserved)
	}
}

// When the stall timer and the pump's wake signal are both ready, select picks
// one at random; the wake branch has to drain the fired timer and rearm it.
// Each waiter starts with a closed wake channel and a timer that has already
// fired, so the wake branch is taken in about half of them. Whichever branch
// wins, a pump that made no progress must still end in outboundStalled.
func TestEnqueueWaitStallsWhenWakeAndTimerRaceWithoutProgress(t *testing.T) {
	t.Parallel()

	const waiters = 48
	const stall = 5 * time.Millisecond

	states := make([]*outboundQueueState, waiters)
	chans := make([]chan protocol.Envelope, waiters)
	for i := range states {
		ch := make(chan protocol.Envelope, 4)
		st := &outboundQueueState{}
		for j := 0; j < bulkFrameLimit(ch); j++ {
			if got := st.enqueue(ch, bulkEnvelope()); got != outboundEnqueued {
				t.Fatalf("seed enqueue = %d", got)
			}
		}
		wake := make(chan struct{})
		close(wake)
		st.wake = wake
		st.mu.Lock() // held until every timer has had time to fire
		states[i], chans[i] = st, ch
	}

	results := make(chan outboundEnqueueResult, waiters)
	for i := range states {
		go func() {
			results <- states[i].enqueueWait(context.Background(), chans[i], bulkEnvelope(), stall)
		}()
	}

	// Every waiter's timer started before it blocked on the lock; give them all
	// time to fire before letting any through.
	<-time.After(10 * stall)
	for _, st := range states {
		st.mu.Unlock()
	}
	// A closed wake channel that nothing replaces would spin the wake branch
	// forever, which the real pump never allows: it nils the channel as it
	// closes it. Do that here so the waiter gets a live channel on its next pass.
	for _, st := range states {
		st.mu.Lock()
		st.wake = nil
		st.mu.Unlock()
	}

	for i := 0; i < waiters; i++ {
		select {
		case got := <-results:
			if got != outboundStalled {
				t.Fatalf("waiter %d = %d, want outboundStalled", i, got)
			}
		case <-time.After(10 * time.Second):
			t.Fatalf("waiter %d never returned", i)
		}
	}
}
