// SPDX-License-Identifier: MIT

package edge

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"github.com/codeswhat/portwing/internal/adapter"
	"github.com/codeswhat/portwing/internal/adapter/drydock"
	"github.com/codeswhat/portwing/internal/protocol"
)

type inventoryUpgradeWriter struct {
	http.ResponseWriter
	conn net.Conn
	buf  *bufio.Reader
}

func (w inventoryUpgradeWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	return w.conn, bufio.NewReadWriter(w.buf, bufio.NewWriter(w.conn)), nil
}

// A real WebSocket pair over net.Pipe. Writes wait for the peer to read and
// the tests can run without binding a listener.
func inventoryWebSockets(t *testing.T) (agent, controller *websocket.Conn) {
	t.Helper()
	client, server := net.Pipe()
	t.Cleanup(func() { _ = client.Close() })
	t.Cleanup(func() { _ = server.Close() })
	if err := server.SetDeadline(time.Now().Add(readTimeout)); err != nil {
		t.Fatal(err)
	}
	type upgradeResult struct {
		conn *websocket.Conn
		err  error
	}
	upgraded := make(chan upgradeResult, 1)
	go func() {
		buf := bufio.NewReader(server)
		req, err := http.ReadRequest(buf)
		if err != nil {
			upgraded <- upgradeResult{err: err}
			return
		}
		defer req.Body.Close()
		w := inventoryUpgradeWriter{ResponseWriter: httptest.NewRecorder(), conn: server, buf: buf}
		upgrader := websocket.Upgrader{HandshakeTimeout: readTimeout}
		conn, err := upgrader.Upgrade(w, req, nil)
		upgraded <- upgradeResult{conn: conn, err: err}
	}()
	dialer := websocket.Dialer{
		HandshakeTimeout: readTimeout,
		NetDialContext:   func(context.Context, string, string) (net.Conn, error) { return client, nil },
	}
	conn, response, err := dialer.DialContext(t.Context(), "ws://controller.test/", nil)
	if response != nil {
		_ = response.Body.Close()
	}
	if err != nil {
		_ = client.Close()
	}
	result := <-upgraded
	if err != nil || result.err != nil {
		t.Fatalf("WebSocket handshake: dial = %v, upgrade = %v", err, result.err)
	}
	return conn, result.conn
}

func fillInventoryEdgeQueue(t *testing.T, c *Client) (chan protocol.Envelope, *outboundQueueState) {
	t.Helper()
	ch, state := installUndrainedQueue(c, sendQueueSize)
	for range cap(ch) - 1 {
		if got := state.enqueue(ch, protocol.Envelope{Type: protocol.TypePing}); got != outboundEnqueued {
			t.Fatalf("pre-filling outbound queue: %v", got)
		}
	}
	return ch, state
}

func awaitInventoryBulkWait(t *testing.T, state *outboundQueueState, done <-chan error) {
	t.Helper()
	timeout := time.NewTimer(readTimeout)
	defer timeout.Stop()
	for {
		state.mu.Lock()
		waiting := state.wake != nil
		state.mu.Unlock()
		if waiting {
			return
		}
		select {
		case err := <-done:
			t.Fatalf("refresh returned %v with the writer blocked and the queue near full", err)
		case <-timeout.C:
			t.Fatal("refresh never waited for capacity")
		default:
			runtime.Gosched()
		}
	}
}

func awaitInventorySend(t *testing.T, done <-chan error) error {
	t.Helper()
	select {
	case err := <-done:
		return err
	case <-time.After(readTimeout):
		t.Fatal("inventory notification did not return")
		return nil
	}
}

func TestEdgeInventoryBurstBackpressure(t *testing.T) {
	t.Parallel()
	agent, controller := inventoryWebSockets(t)
	a := drydock.NewAdapter(nil, "test", drydock.AgentInfo{})
	c := &Client{conn: agent, adapter: a}
	ch, state := fillInventoryEdgeQueue(t, c)
	changes := make([]adapter.Container, 300)
	for i := range changes {
		changes[i] = adapter.Container{ID: fmt.Sprintf("c%d", i), Name: fmt.Sprintf("name-%d", i), Status: "running"}
	}
	ctx, cancel := context.WithCancel(t.Context())
	var producer sync.WaitGroup
	defer func() {
		cancel()
		producer.Wait()
	}()
	done := make(chan error, 1)
	producer.Go(func() {
		done <- a.OnContainerRefresh(ctx, c.currentMessageSender(), changes[:100], changes[100:200], changes[200:])
	})
	awaitInventoryBulkWait(t, state, done)

	c.sendMessage(protocol.Envelope{Type: protocol.TypePong})
	if len(ch) != cap(ch) {
		t.Fatal("control frame did not fit in the reserve")
	}
	pumpDone := make(chan struct{})
	go func() {
		defer close(pumpDone)
		c.sendPump(ctx, ctx, agent, ch)
	}()
	defer func() {
		cancel()
		_ = agent.Close()
		<-pumpDone
	}()
	if err := controller.SetReadDeadline(time.Now().Add(readTimeout)); err != nil {
		t.Fatal(err)
	}
	readFrame := func(wantType string) protocol.Envelope {
		t.Helper()
		var env protocol.Envelope
		if err := controller.ReadJSON(&env); err != nil {
			t.Fatalf("reading %s: %v", wantType, err)
		}
		if env.Type != wantType {
			t.Fatalf("frame type = %q, want %q", env.Type, wantType)
		}
		return env
	}
	for range cap(ch) - 1 {
		readFrame(protocol.TypePing)
	}
	readFrame(protocol.TypePong)
	for i, want := range changes {
		typ := [...]string{protocol.TypeDDContainerAdded, protocol.TypeDDContainerUpdated, protocol.TypeDDContainerRemoved}[i/100]
		env := readFrame(typ)
		var data struct {
			protocol.DDContainerRemovedMessage
			Container struct {
				ID     string
				Name   string
				Status string
			}
		}
		if err := json.Unmarshal(env.Data, &data); err != nil {
			t.Fatal(err)
		}
		id, name := data.ID, data.Name
		if typ != protocol.TypeDDContainerRemoved {
			id, name = data.Container.ID, data.Container.Name
			if data.Container.Status != want.Status {
				t.Fatalf("frame %d status = %q, want %q", i, data.Container.Status, want.Status)
			}
		}
		if id != want.ID || name != want.Name {
			t.Fatalf("frame %d = %s/%s, want %s/%s", i, id, name, want.ID, want.Name)
		}
	}
	if err := awaitInventorySend(t, done); err != nil {
		t.Fatalf("inventory refresh failed: %v", err)
	}
	// Confirm the connection still carries control traffic after the burst.
	c.sendMessage(protocol.Envelope{Type: protocol.TypePong})
	readFrame(protocol.TypePong)
}

func TestEdgeInventoryStalledWriterEvictsConnection(t *testing.T) {
	// Serial because streamStallTimeout is shared with other bulk producers.
	old := streamStallTimeout
	streamStallTimeout = 30 * time.Millisecond
	t.Cleanup(func() { streamStallTimeout = old })

	agent, controller := inventoryWebSockets(t)
	a := drydock.NewAdapter(nil, "test", drydock.AgentInfo{})
	c := &Client{conn: agent, adapter: a}
	fillInventoryEdgeQueue(t, c)
	ctx, cancel := context.WithTimeout(t.Context(), readTimeout)
	defer cancel()
	diff := []adapter.Container{{ID: "web"}}
	if err := a.OnContainerRefresh(ctx, c.currentMessageSender(), diff, diff, diff); !errors.Is(err, errSendQueueStalled) {
		t.Fatalf("refresh error = %v, want stalled queue", err)
	}
	if err := controller.SetReadDeadline(time.Now().Add(readTimeout)); errors.Is(err, io.ErrClosedPipe) {
		return // net.Pipe reports a peer close even before a read.
	} else if err != nil {
		t.Fatal(err)
	}
	if _, _, err := controller.ReadMessage(); !websocket.IsCloseError(err, websocket.CloseAbnormalClosure) {
		t.Fatalf("controller read = %v, want an evicted connection", err)
	}
}

func TestEdgeInventoryCancelWhileSending(t *testing.T) {
	t.Parallel()
	agent, _ := inventoryWebSockets(t)
	a := drydock.NewAdapter(nil, "test", drydock.AgentInfo{})
	c := &Client{conn: agent, adapter: a}
	_, state := fillInventoryEdgeQueue(t, c)
	ctx, cancel := context.WithCancel(t.Context())
	var producer sync.WaitGroup
	defer func() {
		cancel()
		producer.Wait()
	}()
	diff := []adapter.Container{{ID: "web"}}
	done := make(chan error, 1)
	producer.Go(func() {
		done <- a.OnContainerRefresh(ctx, c.currentMessageSender(), diff, diff, diff)
	})
	awaitInventoryBulkWait(t, state, done)
	cancel()
	if err := awaitInventorySend(t, done); !errors.Is(err, context.Canceled) {
		t.Fatalf("refresh error = %v, want context cancellation", err)
	}
	if err := agent.SetReadDeadline(time.Time{}); err != nil {
		t.Fatalf("cancellation evicted the connection: %v", err)
	}
}

func TestEdgeInventoryStallReleasesSlotForNextInitialSync(t *testing.T) {
	// newHealthDaemon uses a real Unix listener. Keep the other backpressure
	// regressions runnable in sandboxes that deny socket binds.
	dir, err := os.MkdirTemp("", "lk") // Darwin Unix socket paths are limited to 104 bytes.
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	socket := filepath.Join(dir, "probe")
	listener, err := net.Listen("unix", socket)
	if errors.Is(err, syscall.EPERM) || errors.Is(err, syscall.EACCES) {
		t.Skipf("sandbox cannot bind a Unix socket: %v", err)
	}
	if err != nil {
		t.Fatal(err)
	}
	_ = listener.Close()

	old := streamStallTimeout
	streamStallTimeout = 30 * time.Millisecond
	t.Cleanup(func() { streamStallTimeout = old })

	_, daemon := newHealthDaemon(t)
	a := drydock.NewAdapter(daemon, "test", drydock.AgentInfo{})
	agent, _ := inventoryWebSockets(t)
	c := &Client{conn: agent, adapter: a}
	_, state := fillInventoryEdgeQueue(t, c)
	ctx, cancel := context.WithTimeout(t.Context(), readTimeout)
	defer cancel()
	var notifyErr error
	err = adapter.RefreshAndNotify(ctx, a, c.currentMessageSender(), func(err error) { notifyErr = err })
	if err != nil || !errors.Is(notifyErr, errSendQueueStalled) {
		t.Fatalf("refresh = %v, notify = %v, want a successful refresh with a stalled notification", err, notifyErr)
	}
	cancel()
	state.closeAndDiscard(c.sendCh)

	nextAgent, _ := inventoryWebSockets(t)
	c.conn = nextAgent
	ch, _ := installUndrainedQueue(c, sendQueueSize)
	nextCtx, cancelNext := context.WithTimeout(t.Context(), readTimeout)
	defer cancelNext()
	syncDone := c.startInitialInventory(nextCtx, make(chan struct{}))
	select {
	case <-syncDone:
	case <-nextCtx.Done():
		t.Fatal("next connection's initial sync was still waiting for the inventory slot")
	}
	for _, want := range []string{protocol.TypeDDComponentSync, protocol.TypeDDContainerSync} {
		select {
		case env := <-ch:
			if env.Type != want {
				t.Fatalf("initial sync frame = %s, want %s", env.Type, want)
			}
		default:
			t.Fatalf("initial sync did not send %s", want)
		}
	}
}
