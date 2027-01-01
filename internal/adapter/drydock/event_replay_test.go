// SPDX-License-Identifier: MIT

package drydock

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/codeswhat/portwing/internal/adapter"
	"github.com/codeswhat/portwing/internal/docker"
	"github.com/codeswhat/portwing/internal/protocol"
)

// replayEvent is a Docker event for container id at timeNano.
func replayEvent(action, id string, nano int64) docker.DockerEvent {
	return docker.DockerEvent{
		Type:     "container",
		Action:   action,
		Actor:    docker.Actor{ID: id, Attributes: map[string]string{"name": id, "exitCode": "137"}},
		Time:     nano / 1e9,
		TimeNano: nano,
	}
}

// eventSink records the dd:container_event payloads sent through it. It is a
// plain MessageSender, so replay uses SendTypedMessage.
type eventSink struct {
	mu   sync.Mutex
	msgs []protocol.DDContainerEventMessage
	err  error
}

func (s *eventSink) SendTypedMessage(msgType string, data any) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if msg, ok := data.(protocol.DDContainerEventMessage); ok && msgType == protocol.TypeDDContainerEvent {
		if s.err != nil {
			return s.err
		}
		s.msgs = append(s.msgs, msg)
	}
	return nil
}

func (s *eventSink) events() []protocol.DDContainerEventMessage {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.msgs)
}

func keysOf(msgs []protocol.DDContainerEventMessage) []string {
	out := make([]string, len(msgs))
	for i, m := range msgs {
		out[i] = m.DedupeKey
	}
	return out
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(time.Millisecond)
	}
}

func replayAdapter(t *testing.T) *Adapter {
	t.Helper()
	client, _, shutdown := newRouteTestDockerClient(t)
	t.Cleanup(shutdown)
	a := NewAdapter(client, "agent", AgentInfo{})
	// These tests assert after each call, so a die is recorded before it
	// returns. The ordered pipeline is covered in events_burst_test.go.
	a.pipe.inline = true
	return a
}

func TestAdapterAdvertisesEventReplay(t *testing.T) {
	t.Parallel()
	if !slices.Contains((&Adapter{}).Capabilities(), protocol.CapEventReplay) {
		t.Fatal("adapter capabilities missing event-replay")
	}
	b := NewSSEBroadcaster(fakeContainerProvider{}, "v-test", AgentInfo{})
	var payload ackPayload
	if err := json.Unmarshal(b.buildAckPayload(), &payload); err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(payload.Data.Capabilities, protocol.CapEventReplay) {
		t.Fatalf("dd:ack capabilities %v missing event-replay", payload.Data.Capabilities)
	}
}

func TestLiveEventCarriesTimeNanoAndDedupeKeyWithoutReplayed(t *testing.T) {
	t.Parallel()
	a := NewAdapter(nil, "agent", AgentInfo{})
	sink := &eventSink{}
	a.OnDockerEvent(context.Background(), sink, replayEvent("die", "abc", 1_700_000_000_123_456_789))

	got := sink.events()
	if len(got) != 1 {
		t.Fatalf("sent %d events, want 1", len(got))
	}
	if got[0].TimeNano != "1700000000123456789" || got[0].DedupeKey != "abc:1700000000123456789:die" || got[0].Replayed {
		t.Fatalf("event = %+v", got[0])
	}
	raw, err := json.Marshal(got[0])
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "replayed") {
		t.Fatalf("live event JSON carries replayed: %s", raw)
	}
	if !strings.Contains(string(raw), `"timeNano":"1700000000123456789"`) {
		t.Fatalf("timeNano is not a JSON string: %s", raw)
	}
}

func TestTimeNanoAbove2Pow53IsExact(t *testing.T) {
	t.Parallel()
	const past53 = 9_007_199_254_740_993 // 2^53 + 1
	msg, ok := ContainerEventFromDocker(replayEvent("die", "abc", past53))
	if !ok {
		t.Fatal("die not forwarded")
	}
	raw, err := json.Marshal(msg)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), `"timeNano":"9007199254740993"`) || !strings.Contains(string(raw), `"dedupeKey":"abc:9007199254740993:die"`) {
		t.Fatalf("json = %s", raw)
	}
}

func fakeClockRing(maxEvents, maxBytes int, maxAge time.Duration) (*eventRing, *time.Time) {
	now := time.Unix(1_700_000_000, 0)
	r := newEventRing()
	r.maxEvents, r.maxBytes, r.maxAge = maxEvents, maxBytes, maxAge
	r.now = func() time.Time { return now }
	return r, &now
}

func ringMsg(i int) protocol.DDContainerEventMessage {
	msg, _ := ContainerEventFromDocker(replayEvent("die", "c", int64(1_700_000_000_000_000_000+i)))
	return msg
}

func TestRingDefaultBounds(t *testing.T) {
	t.Parallel()
	r := newEventRing()
	if r.maxEvents != 512 || r.maxBytes != 1<<20 || r.maxAge != 15*time.Minute {
		t.Fatalf("defaults = %d events, %d bytes, %s", r.maxEvents, r.maxBytes, r.maxAge)
	}
}

func TestRingEvictsOldestByCount(t *testing.T) {
	t.Parallel()
	r, _ := fakeClockRing(3, 1<<20, time.Hour)
	for i := 1; i <= 5; i++ {
		r.add(ringMsg(i), true)
	}
	got := r.after(0)
	if len(got) != 3 || got[0].seq != 3 || got[2].seq != 5 {
		t.Fatalf("held seqs = %v, want 3..5", seqsOf(got))
	}
}

func TestRingEvictsOldestByBytes(t *testing.T) {
	t.Parallel()
	one, _ := json.Marshal(ringMsg(1))
	// Room for two payloads and a half, so a third pushes the oldest out.
	r, _ := fakeClockRing(100, len(one)*5/2, time.Hour)
	for i := 1; i <= 4; i++ {
		r.add(ringMsg(i), true)
	}
	got := r.after(0)
	if len(got) != 2 || got[0].seq != 3 || got[1].seq != 4 {
		t.Fatalf("held seqs = %v, want 3,4", seqsOf(got))
	}
	if r.bytes > r.maxBytes {
		t.Fatalf("ring holds %d bytes over the %d bound", r.bytes, r.maxBytes)
	}
}

func TestRingEvictsByAge(t *testing.T) {
	t.Parallel()
	r, now := fakeClockRing(100, 1<<20, 15*time.Minute)
	r.add(ringMsg(1), true)
	*now = now.Add(10 * time.Minute)
	r.add(ringMsg(2), true)
	*now = now.Add(6 * time.Minute) // first is 16 min old, second 6
	got := r.after(0)
	if len(got) != 1 || got[0].seq != 2 {
		t.Fatalf("held seqs = %v, want only 2", seqsOf(got))
	}
	*now = now.Add(10 * time.Minute)
	r.add(ringMsg(3), true) // add evicts the aged-out one too
	if got := r.after(0); len(got) != 1 || got[0].seq != 3 {
		t.Fatalf("held seqs = %v, want only 3", seqsOf(got))
	}
}

func TestRingRejectsDuplicateDedupeKey(t *testing.T) {
	t.Parallel()
	r, _ := fakeClockRing(10, 1<<20, time.Hour)
	if _, ok := r.add(ringMsg(1), true); !ok {
		t.Fatal("first add rejected")
	}
	if _, ok := r.add(ringMsg(1), true); ok {
		t.Fatal("duplicate dedupeKey accepted")
	}
	if got := r.after(0); len(got) != 1 {
		t.Fatalf("ring holds %d entries, want 1", len(got))
	}
}

func seqsOf(entries []replayEntry) []uint64 {
	out := make([]uint64, len(entries))
	for i, e := range entries {
		out[i] = e.seq
	}
	return out
}

// Events recorded with no controller connected go out only once OnConnect has
// run, in order, flagged replayed; live events after that are not.
func TestReplayHappensOnlyAfterOnConnect(t *testing.T) {
	t.Parallel()
	a := replayAdapter(t)
	const t0 = 1_700_000_000_000_000_000
	a.RecordDockerEvent(replayEvent("die", "web", t0+1))
	a.RecordDockerEvent(replayEvent("die", "db", t0+2))

	// A live event on a sender nobody has authenticated yet (no OnConnect) must
	// queue behind the older ones, not jump ahead of them.
	sink := &eventSink{}
	a.OnDockerEvent(context.Background(), sink, replayEvent("die", "cache", t0+3))
	if got := sink.events(); len(got) != 0 {
		t.Fatalf("sent %v before OnConnect", keysOf(got))
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := a.OnConnect(ctx, sink); err != nil {
		t.Fatal(err)
	}
	got := sink.events()
	want := []string{"web:1700000000000000001:die", "db:1700000000000000002:die", "cache:1700000000000000003:die"}
	if !slices.Equal(keysOf(got), want) {
		t.Fatalf("replayed %v, want %v", keysOf(got), want)
	}
	for _, m := range got {
		if !m.Replayed {
			t.Errorf("%s not flagged replayed", m.DedupeKey)
		}
	}

	a.OnDockerEvent(ctx, sink, replayEvent("die", "late", t0+4))
	got = sink.events()
	if len(got) != 4 || got[3].DedupeKey != "late:1700000000000000004:die" || got[3].Replayed {
		t.Fatalf("live event after replay = %+v", got)
	}
}

// What the controller already took is not sent again on the next session; only
// what was produced after it is.
func TestReplaySkipsEventsDeliveredToAPriorSession(t *testing.T) {
	t.Parallel()
	a := replayAdapter(t)
	const t0 = 1_700_000_000_000_000_000
	a.RecordDockerEvent(replayEvent("die", "web", t0+1))
	a.RecordDockerEvent(replayEvent("die", "db", t0+2))

	// The send pump reports the first as written.
	a.ContainerEventDelivered(json.RawMessage(`{"dedupeKey":"web:1700000000000000001:die"}`))

	sink := &eventSink{}
	if err := a.OnConnect(context.Background(), sink); err != nil {
		t.Fatal(err)
	}
	if got := keysOf(sink.events()); !slices.Equal(got, []string{"db:1700000000000000002:die"}) {
		t.Fatalf("replayed %v, want only db", got)
	}
}

func TestReplayIgnoresUnparseableDeliveryFrames(t *testing.T) {
	t.Parallel()
	a := NewAdapter(nil, "agent", AgentInfo{})
	a.RecordDockerEvent(replayEvent("die", "web", 1_700_000_000_000_000_001))
	a.ContainerEventDelivered(json.RawMessage(`not json`))
	a.ContainerEventDelivered(json.RawMessage(`{}`))
	a.ContainerEventDelivered(json.RawMessage(`{"dedupeKey":"unknown:1:die"}`))
	if got := a.eventRing().deliveredSeq(); got != 0 {
		t.Fatalf("watermark = %d, want 0", got)
	}
}

// A second event stream sighting of the same Docker event is not stored or sent
// twice within a session.
func TestSameEventIsNotSentTwiceInOneSession(t *testing.T) {
	t.Parallel()
	a := replayAdapter(t)
	sink := &eventSink{}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := a.OnConnect(ctx, sink); err != nil {
		t.Fatal(err)
	}
	ev := replayEvent("die", "web", 1_700_000_000_000_000_001)
	a.OnDockerEvent(ctx, sink, ev)
	a.OnDockerEvent(ctx, sink, ev)
	if got := sink.events(); len(got) != 1 {
		t.Fatalf("sent %d, want 1: %v", len(got), keysOf(got))
	}
}

// blockingBulkSender parks the first bulk send until released, so a live event
// can arrive while the replay loop is mid-flight.
type blockingBulkSender struct {
	eventSink
	entered chan struct{}
	release chan struct{}
	once    sync.Once
}

func (s *blockingBulkSender) SendBulkTypedMessage(_ context.Context, msgType string, data any) error {
	if msgType == protocol.TypeDDContainerEvent {
		s.once.Do(func() {
			close(s.entered)
			<-s.release
		})
	}
	return s.SendTypedMessage(msgType, data)
}

func TestLiveEventDuringReplayIsSentOnceInOrder(t *testing.T) {
	t.Parallel()
	a := replayAdapter(t)
	const t0 = 1_700_000_000_000_000_000
	a.RecordDockerEvent(replayEvent("die", "a", t0+1))
	a.RecordDockerEvent(replayEvent("die", "b", t0+2))

	sender := &blockingBulkSender{entered: make(chan struct{}), release: make(chan struct{})}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = a.OnConnect(ctx, sender)
	}()
	<-sender.entered

	// Live events arrive while the replay is parked on its first send.
	live := &eventSink{}
	a.OnDockerEvent(ctx, live, replayEvent("die", "c", t0+3))
	a.OnDockerEvent(ctx, live, replayEvent("die", "d", t0+4))
	if got := live.events(); len(got) != 0 {
		t.Fatalf("live path sent %v while replay was running", keysOf(got))
	}
	close(sender.release)
	<-done

	want := []string{"a:1700000000000000001:die", "b:1700000000000000002:die", "c:1700000000000000003:die", "d:1700000000000000004:die"}
	if got := keysOf(sender.events()); !slices.Equal(got, want) {
		t.Fatalf("session saw %v, want %v", got, want)
	}
	if got := live.events(); len(got) != 0 {
		t.Fatalf("live sender also got %v", keysOf(got))
	}
	a.OnDockerEvent(ctx, live, replayEvent("die", "e", t0+5))
	if got := keysOf(live.events()); !slices.Equal(got, []string{"e:1700000000000000005:die"}) {
		t.Fatalf("live after catch-up = %v", got)
	}
}

// A live send that fails hands the event to the replay loop, so a drop on a
// full queue is retried rather than lost.
func TestFailedLiveSendIsRetriedByReplay(t *testing.T) {
	t.Parallel()
	a := replayAdapter(t)
	session := &eventSink{}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := a.OnConnect(ctx, session); err != nil {
		t.Fatal(err)
	}

	lossy := &eventSink{err: adapter.ErrMessageDropped}
	a.OnDockerEvent(ctx, lossy, replayEvent("die", "web", 1_700_000_000_000_000_001))

	waitFor(t, "the dropped event to be replayed on the session sender", func() bool { return len(session.events()) == 1 })
	got := session.events()[0]
	if !got.Replayed || got.DedupeKey != "web:1700000000000000001:die" {
		t.Fatalf("retried event = %+v", got)
	}
	waitFor(t, "the session to go live again", func() bool {
		a.sessMu.Lock()
		defer a.sessMu.Unlock()
		return a.sess.live
	})
}

func TestReplayStopsWhenSessionContextEnds(t *testing.T) {
	t.Parallel()
	a := replayAdapter(t)
	a.RecordDockerEvent(replayEvent("die", "web", 1_700_000_000_000_000_001))
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	sink := &eventSink{}
	if err := a.OnConnect(ctx, sink); !errors.Is(err, context.Canceled) {
		t.Fatalf("OnConnect: %v, want context.Canceled", err)
	}
	if got := sink.events(); len(got) != 0 {
		t.Fatalf("sent %v on a dead session", keysOf(got))
	}
	// A live event on the dead session is only recorded.
	a.OnDockerEvent(ctx, sink, replayEvent("die", "db", 1_700_000_000_000_000_002))
	if got := sink.events(); len(got) != 0 {
		t.Fatalf("sent %v on a dead session", keysOf(got))
	}
	// The next session gets both, in order.
	next := &eventSink{}
	if err := a.OnConnect(context.Background(), next); err != nil {
		t.Fatal(err)
	}
	if got := keysOf(next.events()); len(got) != 2 {
		t.Fatalf("next session replayed %v, want both", got)
	}
}

func TestReplayInterruptedBySenderErrorRestartsOnNextEvent(t *testing.T) {
	t.Parallel()
	a := replayAdapter(t)
	a.RecordDockerEvent(replayEvent("die", "web", 1_700_000_000_000_000_001))
	sink := &eventSink{err: errors.New("boom")}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := a.OnConnect(ctx, sink); err != nil {
		t.Fatal(err)
	}
	sink.mu.Lock()
	sink.err = nil
	sink.mu.Unlock()

	a.OnDockerEvent(ctx, sink, replayEvent("die", "db", 1_700_000_000_000_000_002))
	waitFor(t, "both events after the retry", func() bool { return len(sink.events()) == 2 })
	if got := keysOf(sink.events()); got[0] != "web:1700000000000000001:die" || got[1] != "db:1700000000000000002:die" {
		t.Fatalf("order after retry = %v", got)
	}
}

// ---------------------------------------------------------------------------
// Standard mode (SSE)
// ---------------------------------------------------------------------------

type sseReader struct {
	t     *testing.T
	lines chan string
}

func openSSE(t *testing.T, a *Adapter) (*sseReader, func()) {
	t.Helper()
	srv := httptest.NewServer(a.sse)
	resp, err := http.Get(srv.URL) //nolint:bodyclose // closed by the returned cleanup
	if err != nil {
		t.Fatal(err)
	}
	r := &sseReader{t: t, lines: make(chan string, 64)}
	go func() {
		sc := bufio.NewScanner(resp.Body)
		sc.Buffer(make([]byte, 0, 1<<20), 1<<20)
		for sc.Scan() {
			if data, ok := strings.CutPrefix(sc.Text(), "data: "); ok {
				r.lines <- data
			}
		}
		close(r.lines)
	}()
	return r, func() {
		resp.Body.Close()
		srv.CloseClientConnections()
		srv.Close()
	}
}

func (r *sseReader) nextContainerEvent() (string, protocol.DDContainerEventMessage, string) {
	r.t.Helper()
	for {
		select {
		case data, ok := <-r.lines:
			if !ok {
				r.t.Fatal("SSE stream closed")
			}
			if !strings.Contains(data, `"type":"dd:container-event"`) {
				continue
			}
			var frame struct {
				Data protocol.DDContainerEventMessage `json:"data"`
			}
			_ = json.Unmarshal([]byte(data), &frame)
			return frame.Data.DedupeKey, frame.Data, data
		case <-time.After(3 * time.Second):
			r.t.Fatal("timed out waiting for an SSE container event")
		}
	}
}

// waitSSELive waits until n SSE clients are registered and none is still
// catching up.
func waitSSELive(t *testing.T, a *Adapter, n int) {
	t.Helper()
	waitFor(t, "SSE clients to finish catching up", func() bool {
		a.sse.mu.RLock()
		defer a.sse.mu.RUnlock()
		if len(a.sse.clients) != n {
			return false
		}
		for _, c := range a.sse.clients {
			if c.replaying.Load() {
				return false
			}
		}
		return true
	})
}

// Events produced with no controller connected are replayed, flagged, to the
// first SSE session that connects, then live ones follow unflagged. A session
// that connects after the first took them gets no repeat.
func TestSSEReplaysMissedEventsOnConnectThenGoesLive(t *testing.T) {
	t.Parallel()
	a := NewAdapter(nil, "agent", AgentInfo{})
	const t0 = 1_700_000_000_000_000_000
	a.OnDockerEvent(context.Background(), nil, replayEvent("die", "web", t0+1))
	a.OnDockerEvent(context.Background(), nil, replayEvent("die", "db", t0+2))

	first, closeFirst := openSSE(t, a)
	defer closeFirst()
	for _, want := range []string{"web:1700000000000000001:die", "db:1700000000000000002:die"} {
		key, msg, _ := first.nextContainerEvent()
		if key != want || !msg.Replayed {
			t.Fatalf("replayed event = %+v, want %s flagged replayed", msg, want)
		}
	}

	waitSSELive(t, a, 1)
	a.OnDockerEvent(context.Background(), nil, replayEvent("die", "cache", t0+3))
	key, msg, raw := first.nextContainerEvent()
	if key != "cache:1700000000000000003:die" || msg.Replayed || strings.Contains(raw, "replayed") {
		t.Fatalf("live event = %s", raw)
	}

	// Everything was written, so a controller connecting now is not sent it again.
	waitFor(t, "the watermark to reach the live event", func() bool { return a.eventRing().deliveredSeq() == 3 })
	second, closeSecond := openSSE(t, a)
	defer closeSecond()
	waitSSELive(t, a, 2)
	a.OnDockerEvent(context.Background(), nil, replayEvent("die", "after", t0+4))
	key, msg, _ = second.nextContainerEvent()
	if key != "after:1700000000000000004:die" || msg.Replayed {
		t.Fatalf("second session first event = %+v, want only the new live one", msg)
	}
}

func TestSSEBroadcastSkipsReplayingClientAndAlreadySentSeq(t *testing.T) {
	t.Parallel()
	b := NewSSEBroadcaster(fakeContainerProvider{}, "v-test", AgentInfo{})
	catching := &SSEClient{id: "catching", events: make(chan sseFrame, 4)}
	catching.replaying.Store(true)
	ahead := &SSEClient{id: "ahead", events: make(chan sseFrame, 4)}
	ahead.cursor.Store(5)
	live := &SSEClient{id: "live", events: make(chan sseFrame, 4)}
	b.mu.Lock()
	for _, c := range []*SSEClient{catching, ahead, live} {
		b.clients[c.id] = c
	}
	b.mu.Unlock()

	b.broadcastContainerEvent(5, protocol.DDContainerEventMessage{ContainerID: "x", Action: "die"})
	if len(catching.events) != 0 || len(ahead.events) != 0 {
		t.Fatalf("catching=%d ahead=%d queued, want both skipped", len(catching.events), len(ahead.events))
	}
	if len(live.events) != 1 || live.cursor.Load() != 5 {
		t.Fatalf("live queued %d cursor %d, want 1 and 5", len(live.events), live.cursor.Load())
	}
}

// ---------------------------------------------------------------------------
// Review follow-ups
// ---------------------------------------------------------------------------

// Two seconds-only events for one container in the same second have the same
// key, so the ring can't treat the key as an identity and keeps both.
func TestRecordKeepsDistinctSecondsOnlyEvents(t *testing.T) {
	t.Parallel()
	a := &Adapter{} // zero value: the ring is created on first use
	ev := docker.DockerEvent{Type: "container", Action: "restart", Actor: docker.Actor{ID: "web"}, Time: 1_700_000_000}
	a.RecordDockerEvent(ev)
	a.RecordDockerEvent(ev)
	if got := a.eventRing().after(0); len(got) != 2 {
		t.Fatalf("ring holds %d events, want both seconds-only restarts", len(got))
	}
	// With real nanosecond time the same key is one event.
	ev.TimeNano = 1_700_000_000_000_000_001
	a.RecordDockerEvent(ev)
	a.RecordDockerEvent(ev)
	if got := a.eventRing().after(0); len(got) != 3 {
		t.Fatalf("ring holds %d events, want 3 (nano-resolution duplicate dropped)", len(got))
	}
}

// An event recorded as "no controller" just after a session went live is sent
// ahead of newer live events, not skipped by the delivery watermark.
func TestEventRecordedAfterSessionWentLiveIsReplayedFirst(t *testing.T) {
	t.Parallel()
	a := replayAdapter(t)
	sink := &eventSink{}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := a.OnConnect(ctx, sink); err != nil {
		t.Fatal(err)
	}
	const t0 = 1_700_000_000_000_000_000

	a.RecordDockerEvent(replayEvent("die", "late-record", t0+1))
	a.OnDockerEvent(ctx, sink, replayEvent("die", "live", t0+2))

	waitFor(t, "both events", func() bool { return len(sink.events()) == 2 })
	got := keysOf(sink.events())
	if !slices.Equal(got, []string{"late-record:1700000000000000001:die", "live:1700000000000000002:die"}) {
		t.Fatalf("order = %v", got)
	}
	waitFor(t, "the session to go live again", func() bool {
		a.sessMu.Lock()
		defer a.sessMu.Unlock()
		return a.sess.live
	})
	// With no live session a recorded event is only recorded.
	idle := replayAdapter(t)
	idle.RecordDockerEvent(replayEvent("die", "x", t0+3))
	if idle.sess != nil {
		t.Fatal("recording created a session")
	}
}

func TestSendLiveEventSkipsEventTheReplayAlreadySent(t *testing.T) {
	t.Parallel()
	a := replayAdapter(t)
	sink := &eventSink{}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := a.OnConnect(ctx, sink); err != nil {
		t.Fatal(err)
	}
	entry, ok := a.recordEvent(context.Background(), replayEvent("die", "web", 1_700_000_000_000_000_001))
	if !ok {
		t.Fatal("event not recorded")
	}
	a.sessMu.Lock()
	a.sess.cursor = entry.seq // the replay loop got to it first
	a.sessMu.Unlock()
	a.sendLiveEvent(sink, entry)
	if got := sink.events(); len(got) != 0 {
		t.Fatalf("sent %v again", keysOf(got))
	}
}

// With no session yet (first connection, queue published before OnConnect) a
// live event is sent but does not move the delivery watermark, so the session
// that starts next replays it if the socket never wrote it.
func TestDirectSendBeforeFirstSessionDoesNotAdvanceWatermark(t *testing.T) {
	t.Parallel()
	a := replayAdapter(t)
	const t0 = 1_700_000_000_000_000_000

	failing := &eventSink{err: errors.New("queue gone")}
	a.OnDockerEvent(context.Background(), failing, replayEvent("die", "lost", t0+1))

	sink := &eventSink{}
	a.OnDockerEvent(context.Background(), sink, replayEvent("die", "first", t0+2))
	a.OnDockerEvent(context.Background(), sink, replayEvent("die", "second", t0+3))
	if got := keysOf(sink.events()); len(got) != 0 {
		// "lost" is still pending ahead of them, so they wait for the session.
		t.Fatalf("sent %v ahead of an unsent older event", got)
	}
	if got := a.eventRing().deliveredSeq(); got != 0 {
		t.Fatalf("watermark = %d, want 0", got)
	}

	next := &eventSink{}
	if err := a.OnConnect(context.Background(), next); err != nil {
		t.Fatal(err)
	}
	if got := keysOf(next.events()); len(got) != 3 || got[0] != "lost:1700000000000000001:die" {
		t.Fatalf("session replayed %v, want all three in order", got)
	}
}

func TestReplayStopsWhenContextEndsMidReplay(t *testing.T) {
	t.Parallel()
	a := replayAdapter(t)
	const t0 = 1_700_000_000_000_000_000
	a.RecordDockerEvent(replayEvent("die", "a", t0+1))
	a.RecordDockerEvent(replayEvent("die", "b", t0+2))

	sender := &blockingBulkSender{entered: make(chan struct{}), release: make(chan struct{})}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = a.OnConnect(ctx, sender)
	}()
	<-sender.entered
	cancel()
	close(sender.release)
	<-done
	if got := keysOf(sender.events()); len(got) != 1 {
		t.Fatalf("sent %v, want only the first before the context ended", got)
	}
}

// flakyWriter is a ResponseWriter whose flush starts failing after okFlushes
// successful ones, as a dropped client does. Its Flush satisfies http.Flusher;
// FlushError is what http.ResponseController reports.
type flakyWriter struct {
	mu        sync.Mutex
	header    http.Header
	body      strings.Builder
	okFlushes int
	flushes   int
	writeErr  error
}

func (w *flakyWriter) Header() http.Header {
	if w.header == nil {
		w.header = http.Header{}
	}
	return w.header
}

func (w *flakyWriter) WriteHeader(int) {}

func (w *flakyWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.writeErr != nil {
		return 0, w.writeErr
	}
	return w.body.Write(p)
}

func (w *flakyWriter) Flush() {}

func (w *flakyWriter) FlushError() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.flushes++
	if w.flushes > w.okFlushes {
		return errors.New("client gone")
	}
	return nil
}

func serveFlaky(t *testing.T, a *Adapter, w *flakyWriter, ctx context.Context, done chan<- struct{}) {
	t.Helper()
	go func() {
		defer close(done)
		a.sse.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/", nil).WithContext(ctx))
	}()
}

func clientCount(a *Adapter) int {
	a.sse.mu.RLock()
	defer a.sse.mu.RUnlock()
	return len(a.sse.clients)
}

// A replayed frame whose flush fails is not counted as delivered, and the
// client is dropped, so the next session still gets it.
func TestSSEReplayFlushFailureLeavesEventUndelivered(t *testing.T) {
	t.Parallel()
	a := NewAdapter(nil, "agent", AgentInfo{})
	a.OnDockerEvent(context.Background(), nil, replayEvent("die", "web", 1_700_000_000_000_000_001))

	w := &flakyWriter{okFlushes: 3} // Headers, ack and snapshot reach the client.
	done := make(chan struct{})
	serveFlaky(t, a, w, context.Background(), done)
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("ServeHTTP did not return after the flush failed")
	}
	if got := a.eventRing().deliveredSeq(); got != 0 {
		t.Fatalf("watermark = %d, want 0 after a failed flush", got)
	}
	if n := clientCount(a); n != 0 {
		t.Fatalf("%d clients left registered", n)
	}
}

func TestSSEReplayWriteFailureReturnsFalse(t *testing.T) {
	t.Parallel()
	a := NewAdapter(nil, "agent", AgentInfo{})
	a.OnDockerEvent(context.Background(), nil, replayEvent("die", "web", 1_700_000_000_000_000_001))
	client := &SSEClient{id: "c", events: make(chan sseFrame, 1)}
	w := &flakyWriter{writeErr: errors.New("closed")}
	stream := &sseWriter{ctx: context.Background(), w: w, rc: http.NewResponseController(w)}
	if a.sse.replayMissedEvents(stream, client) {
		t.Fatal("replay reported success on a failed write")
	}
}

// A live frame whose flush fails is not counted as delivered either.
func TestSSELiveFlushFailureLeavesEventUndelivered(t *testing.T) {
	t.Parallel()
	a := NewAdapter(nil, "agent", AgentInfo{})
	w := &flakyWriter{okFlushes: 3} // Fail the first live frame after the preamble.
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan struct{})
	serveFlaky(t, a, w, ctx, done)
	waitSSELive(t, a, 1)

	a.OnDockerEvent(context.Background(), nil, replayEvent("die", "web", 1_700_000_000_000_000_001))
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("ServeHTTP did not return after the flush failed")
	}
	if got := a.eventRing().deliveredSeq(); got != 0 {
		t.Fatalf("watermark = %d, want 0 after a failed flush", got)
	}
}

// injectOnSecondRead arms the ring so that its second eviction pass, which is
// the second after() call, finds one more entry. It stands in for an event
// recorded between a replay loop's empty read and its under-lock recheck.
func injectOnSecondRead(r *eventRing, msg protocol.DDContainerEventMessage) {
	reads := 0
	r.now = func() time.Time {
		reads++
		if reads == 2 {
			r.appendLocked(msg) // evictLocked holds r.mu here
		}
		return time.Now()
	}
}

func TestReplayLoopSendsEventRecordedBeforeItFlipsLive(t *testing.T) {
	t.Parallel()
	a := replayAdapter(t)
	late, _ := ContainerEventFromDocker(replayEvent("die", "late", 1_700_000_000_000_000_001))
	injectOnSecondRead(a.eventRing(), late)

	sink := &eventSink{}
	if err := a.OnConnect(context.Background(), sink); err != nil {
		t.Fatal(err)
	}
	if got := keysOf(sink.events()); !slices.Equal(got, []string{late.DedupeKey}) {
		t.Fatalf("replayed %v, want the late event", got)
	}
	a.sessMu.Lock()
	defer a.sessMu.Unlock()
	if !a.sess.live {
		t.Fatal("session did not go live after the late event")
	}
}

func TestSSEReplaySendsEventRecordedBeforeItFlipsLive(t *testing.T) {
	t.Parallel()
	a := NewAdapter(nil, "agent", AgentInfo{})
	late, _ := ContainerEventFromDocker(replayEvent("die", "late", 1_700_000_000_000_000_001))
	injectOnSecondRead(a.eventRing(), late)

	w := &flakyWriter{okFlushes: 100}
	client := &SSEClient{id: "c", events: make(chan sseFrame, 1)}
	client.replaying.Store(true)
	stream := &sseWriter{ctx: context.Background(), w: w, rc: http.NewResponseController(w)}
	if !a.sse.replayMissedEvents(stream, client) {
		t.Fatal("replay failed")
	}
	if !strings.Contains(w.body.String(), late.DedupeKey) || client.replaying.Load() {
		t.Fatalf("body = %q replaying = %v", w.body.String(), client.replaying.Load())
	}
}

// A sequenced frame that finds the client's buffer full closes the client
// instead of being skipped. Otherwise a later event that flushed would move the
// watermark past it, and the reconnect could never resend it.
func TestSSEFullBufferClosesClientAndReconnectReplaysTheDroppedEvent(t *testing.T) {
	t.Parallel()
	a := NewAdapter(nil, "agent", AgentInfo{})
	const t0 = 1_700_000_000_000_000_000
	slow := &SSEClient{id: "slow", events: make(chan sseFrame, 1)}
	a.sse.mu.Lock()
	a.sse.clients[slow.id] = slow
	a.sse.mu.Unlock()

	a.OnDockerEvent(context.Background(), nil, replayEvent("die", "one", t0+1)) // fills the buffer
	a.OnDockerEvent(context.Background(), nil, replayEvent("die", "two", t0+2)) // finds it full
	a.OnDockerEvent(context.Background(), nil, replayEvent("die", "three", t0+3))

	if n := clientCount(a); n != 0 {
		t.Fatalf("%d clients still registered, want the full one closed", n)
	}
	// What ServeHTTP would do: write the buffered frame, then see the channel close.
	frame, ok := <-slow.events
	if !ok || frame.seq != 1 {
		t.Fatalf("buffered frame = %+v ok=%v, want seq 1", frame, ok)
	}
	a.eventRing().markDelivered(frame.seq)
	if _, ok := <-slow.events; ok {
		t.Fatal("client channel still open")
	}
	if got := a.eventRing().deliveredSeq(); got != 1 {
		t.Fatalf("watermark = %d, want 1 (the dropped event was never flushed)", got)
	}

	reconnect, closeReconnect := openSSE(t, a)
	defer closeReconnect()
	for _, want := range []string{"two:1700000000000000002:die", "three:1700000000000000003:die"} {
		key, msg, _ := reconnect.nextContainerEvent()
		if key != want || !msg.Replayed {
			t.Fatalf("reconnect replayed %+v, want %s", msg, want)
		}
	}
}

// A frame sent directly on the first connection, before OnConnect, is not sent
// again by that connection's own replay. If the connection dies before the
// frame is written, the next session replays it.
func TestDirectSendIsNotRepeatedByItsOwnSessionButReplayedByTheNext(t *testing.T) {
	t.Parallel()
	a := replayAdapter(t)
	first := &eventSink{}
	a.OnDockerEvent(context.Background(), first, replayEvent("die", "web", 1_700_000_000_000_000_001))
	if got := first.events(); len(got) != 1 || got[0].Replayed {
		t.Fatalf("direct send = %+v, want one live frame", got)
	}

	ctx, cancel := context.WithCancel(context.Background())
	if err := a.OnConnect(ctx, first); err != nil {
		t.Fatal(err)
	}
	if got := first.events(); len(got) != 1 {
		t.Fatalf("sink has %d copies after OnConnect, want exactly one: %v", len(got), keysOf(got))
	}
	cancel()

	// The socket never wrote it, so the watermark is untouched and the next
	// session sends it again.
	next := &eventSink{}
	if err := a.OnConnect(context.Background(), next); err != nil {
		t.Fatal(err)
	}
	if got := next.events(); len(got) != 1 || !got[0].Replayed || got[0].DedupeKey != "web:1700000000000000001:die" {
		t.Fatalf("next session replayed %+v", got)
	}
}
