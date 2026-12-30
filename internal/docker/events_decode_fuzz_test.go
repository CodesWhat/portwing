// SPDX-License-Identifier: MIT

package docker

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

// fuzzEventsTransport answers every Docker API request with 200 and a canned
// events body and records what was asked.
type fuzzEventsTransport struct {
	body     []byte
	requests []*http.Request
}

func (rt *fuzzEventsTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	rt.requests = append(rt.requests, req)
	return &http.Response{
		StatusCode: http.StatusOK,
		Status:     "200 OK",
		Proto:      "HTTP/1.1",
		ProtoMajor: 1,
		ProtoMinor: 1,
		Header:     http.Header{},
		Body:       io.NopCloser(bytes.NewReader(rt.body)),
		Request:    req,
	}, nil
}

// FuzzEventStreamDecode feeds arbitrary bytes to the Docker /events reader as
// the daemon's response body. The stream is a JSON sequence from a socket the
// agent trusts to be Docker but not to be well formed, and every decoded event
// goes on to Drydock. The reader may not panic and:
//
//   - asks Docker once, with no since on the first attempt and the resume
//     cursor as since on a later one;
//   - fails exactly when an independent decode of the same bytes hits an error
//     other than a clean end of stream;
//   - delivers only events of type container (or an untyped one) with an
//     allowed action, in order, each at most once per dedupe key;
//   - reads only a known health, or none, out of a health_status event;
//   - marks an event Replayed only on a since-backfill, and only when it
//     predates the request;
//   - leaves the resume cursor at the newest event time it saw, positive, and
//     in a form FormatEventsSince renders and a reader recovers exactly.
//
// The file is self-contained on purpose: ClusterFuzzLite lifts only the
// _test.go file that holds the Fuzz function into a package build.
func FuzzEventStreamDecode(f *testing.F) {
	f.Add([]byte(`{"status":"start","id":"c1","from":"nginx","Type":"container","Action":"start","Actor":{"ID":"c1","Attributes":{"name":"web"}},"time":1800000000,"timeNano":1800000000000000001}`+"\n"), false)
	f.Add([]byte(`{"Type":"container","Action":"die","Actor":{"ID":"c1","Attributes":{"exitCode":"1"}},"time":1800000001,"timeNano":1800000001000000000}`+"\n"+
		`{"Type":"container","Action":"health_status: healthy","Actor":{"ID":"c1"},"timeNano":1800000002000000000}`+"\n"), false)
	f.Add([]byte(`{"Type":"container","Action":"start","Actor":{"ID":"c1"},"timeNano":5}`+"\n"+`{"Type":"container","Action":"start","Actor":{"ID":"c1"},"timeNano":5}`+"\n"), true)
	f.Add([]byte(`{"Type":"container","Action":"start","Actor":{"ID":"c1"},"time":1799999999}`+"\n"+`{"Type":"container","Action":"start","Actor":{"ID":"c1"},"time":1799999999}`+"\n"), true)
	f.Add([]byte(`{"Type":"container","Action":"start","Actor":{"ID":"c1"},"timeNano":1799999999000000000}`+"\n"+`{"Type":"container","Action":"stop","Actor":{"ID":"c1"},"timeNano":1800000009000000000}`+"\n"), true)
	f.Add([]byte(`{"Type":"network","Action":"connect","Actor":{"ID":"n1"},"timeNano":9}`+"\n"), false)
	f.Add([]byte(`{"Type":"container","Action":"exec_start: sh","Actor":{"ID":"c1"},"timeNano":9}`+"\n"), false)
	f.Add([]byte(`{"Action":"create","id":"c2","time":1}`+"\n"), false)
	f.Add([]byte(`{"Type":"container","Action":"start","time":9223372036854775807}`+"\n"), true)
	f.Add([]byte(`{"Type":"container","Action":"start","timeNano":-9223372036854775808}`+"\n"), false)
	f.Add([]byte(`{"Type":"container","Action":"start","timeNano":9223372036854775807}`+"\n"), true)
	f.Add([]byte(`{"Type":"container","Action":"start"`), false)
	f.Add([]byte(`{"Type":"container","Action":"start"}{"Type":"container","Action":"stop"}`), false)
	f.Add([]byte(`{"Action":"start"}`+"\n"+`NOT_JSON`+"\n"), false)
	f.Add([]byte(`[{"Action":"start"}]`), false)
	f.Add([]byte(`{"Action":["start"]}`), false)
	f.Add([]byte(`{"Actor":{"Attributes":{"a":1}}}`), false)
	f.Add([]byte(`null`), false)
	f.Add([]byte(`{}`), true)
	f.Add([]byte(" \n\n "), false)
	f.Add([]byte(`{"Type":"container","Action":"health_status","HealthStatus":"unhealthy","Actor":{"ID":"c1"},"timeNano":9}`+"\n"), false)
	f.Add([]byte(`{"Type":"container","Action":"health_status: wobbly","Actor":{"ID":"c1"},"timeNano":9}`+"\n"), false)
	f.Add([]byte(nil), false)

	f.Fuzz(func(t *testing.T, body []byte, retry bool) {
		start := time.Unix(1800000000, 0)
		transport := &fuzzEventsTransport{body: body}
		client := &Client{
			socketPath:   "/var/run/docker.sock",
			apiVersion:   "v1.44",
			httpClient:   &http.Client{Transport: transport},
			streamClient: &http.Client{Transport: transport},
		}
		es := &EventStream{client: client, attempted: retry, now: func() time.Time { return start }}
		ch := make(chan DockerEvent, len(body)+1)

		err := es.readEvents(context.Background(), ch)
		close(ch)
		var got []DockerEvent
		for ev := range ch {
			got = append(got, ev)
		}

		if len(transport.requests) != 1 {
			t.Fatalf("made %d requests, want 1", len(transport.requests))
		}
		query := transport.requests[0].URL.Query()
		wantSince := []string(nil)
		if retry {
			wantSince = []string{"1800000000.000000000"}
		}
		if got := query["since"]; !slices.Equal(got, wantSince) {
			t.Fatalf("since = %q, want %q", got, wantSince)
		}

		// Reference: decode the same bytes with the same decoder, stopping at
		// the first error, and apply the delivery rules with plain slices.
		var decoded []DockerEvent
		var refErr error
		dec := json.NewDecoder(bytes.NewReader(body))
		for {
			var ev DockerEvent
			if e := dec.Decode(&ev); e != nil {
				if !errors.Is(e, io.EOF) {
					refErr = e
				}
				break
			}
			decoded = append(decoded, ev)
		}
		if (err != nil) != (refErr != nil) {
			t.Fatalf("readEvents error = %v, reference decode error = %v", err, refErr)
		}

		initial := start.UnixNano()
		wantCursor := initial
		for _, ev := range decoded {
			if n := ev.Nano(); n > wantCursor {
				wantCursor = n
			}
		}
		if es.cursor != wantCursor {
			t.Fatalf("cursor = %d, want %d", es.cursor, wantCursor)
		}
		if es.cursor <= 0 {
			t.Fatalf("cursor = %d, want positive", es.cursor)
		}
		since := FormatEventsSince(es.cursor)
		sec, nano, ok := strings.Cut(since, ".")
		if !ok || len(nano) != 9 {
			t.Fatalf("FormatEventsSince(%d) = %q, want <seconds>.<9 digits>", es.cursor, since)
		}
		s, e1 := strconv.ParseInt(sec, 10, 64)
		n, e2 := strconv.ParseInt(nano, 10, 64)
		if e1 != nil || e2 != nil || s*int64(time.Second)+n != es.cursor {
			t.Fatalf("FormatEventsSince(%d) = %q does not round-trip", es.cursor, since)
		}

		seen := map[string]bool{}
		var want []DockerEvent
		for _, ev := range decoded {
			if ev.Type != "" && ev.Type != "container" {
				continue
			}
			if !allowedActions[ev.Action] && !strings.HasPrefix(ev.Action, "health_status: ") {
				continue
			}
			if ev.TimeNano != 0 {
				key := ev.DedupeKey()
				if seen[key] {
					continue
				}
				seen[key] = true
			}
			ev.Replayed = retry && ev.Nano() < initial
			want = append(want, ev)
		}
		// The dedupe set is bounded; past its size an old key may be forgotten.
		if len(seen) <= seenEventKeys {
			if len(got) != len(want) {
				t.Fatalf("delivered %d events, want %d", len(got), len(want))
			}
			for i := range got {
				if got[i].DedupeKey() != want[i].DedupeKey() || got[i].Action != want[i].Action ||
					got[i].Replayed != want[i].Replayed || got[i].HealthStatus != want[i].HealthStatus {
					t.Fatalf("event %d = %+v, want %+v", i, got[i], want[i])
				}
			}
		}
		for _, ev := range got {
			health, ok := ev.Health()
			if ok != strings.HasPrefix(ev.Action, "health_status") {
				t.Fatalf("Health() ok = %v for action %q", ok, ev.Action)
			}
			switch health {
			case "", "healthy", "unhealthy", "starting":
			default:
				t.Fatalf("Health() = %q for %+v", health, ev)
			}
			if ev.Replayed && !retry {
				t.Fatalf("live event marked Replayed: %+v", ev)
			}
		}
	})
}
