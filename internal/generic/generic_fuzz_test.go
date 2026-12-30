// SPDX-License-Identifier: MIT

package generic

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/codeswhat/portwing/internal/docker"
)

// fuzzLabelMap turns one fuzz string into an attribute map. Each line is
// "key=value" (a line with no "=" is a key with an empty value), so a single
// input can carry any mix of synthetic and real keys. A later line wins when a
// key repeats, the way a map literal would.
func fuzzLabelMap(s string) map[string]string {
	if s == "" {
		return nil
	}
	m := make(map[string]string)
	for _, line := range strings.Split(s, "\n") {
		k, v, _ := strings.Cut(line, "=")
		m[k] = v
	}
	return m
}

// FuzzGenericFilterLabels drives filterLabels with arbitrary attribute maps and
// checks that it:
//
//   - never panics;
//   - returns nil exactly when no non-synthetic key is present, never an empty
//     non-nil map;
//   - returns every non-synthetic input pair unchanged and nothing else, so the
//     output is a subset of the input and no synthetic key survives;
//   - is idempotent;
//   - does not alias its input, so mutating the result leaves the attributes
//     alone.
//
// The file is self-contained on purpose: ClusterFuzzLite compiles only the
// _test.go file that declares the target, so helpers live here.
func FuzzGenericFilterLabels(f *testing.F) {
	for _, seed := range []string{
		"",
		"\n",
		"=",
		"name=web\nimage=nginx:latest",
		"name=web\ncom.example.team=infra",
		"exitCode=137\nsignal=9\nrestarting=false\nexecID=abc",
		"maintainer=a@b.c\norg.opencontainers.image.created=2026-01-01\norg.opencontainers.image.revision=abc\norg.opencontainers.image.source=https://x\norg.opencontainers.image.title=t\norg.opencontainers.image.url=u\norg.opencontainers.image.version=1",
		"org.opencontainers.image.description=kept\norg.opencontainers.image.vendor=kept",
		"Name=case\nIMAGE=case\nname =space\n name=lead",
		"com.docker.compose.project=app\ncom.docker.compose.service=web",
		"k=v=w\nk=again",
		"=empty-key\nempty-value=",
		"name",
		"drydock.watch=true\ndrydock.tag.include=^v\\d+$",
		"\x00=\x00\nname=\x00",
	} {
		f.Add(seed)
	}

	f.Fuzz(func(t *testing.T, raw string) {
		attrs := fuzzLabelMap(raw)
		before := make(map[string]string, len(attrs))
		for k, v := range attrs {
			before[k] = v
		}

		out := filterLabels(attrs)

		if len(attrs) != len(before) {
			t.Fatalf("input map resized: %d -> %d", len(before), len(attrs))
		}
		for k, v := range before {
			if got, ok := attrs[k]; !ok || got != v {
				t.Fatalf("input pair %q changed: %q -> %q (present=%v)", k, v, got, ok)
			}
		}

		wantCount := 0
		for k := range before {
			if !syntheticKeys[k] {
				wantCount++
			}
		}
		if wantCount == 0 {
			if out != nil {
				t.Fatalf("no real labels but result is %#v, want nil", out)
			}
		} else if out == nil {
			t.Fatalf("%d real labels but result is nil", wantCount)
		}
		if len(out) != wantCount {
			t.Fatalf("result has %d pairs, want %d: %#v", len(out), wantCount, out)
		}
		for k, v := range out {
			if syntheticKeys[k] {
				t.Fatalf("synthetic key %q survived", k)
			}
			orig, ok := before[k]
			if !ok {
				t.Fatalf("result key %q is not in the input", k)
			}
			if orig != v {
				t.Fatalf("result value for %q is %q, input had %q", k, v, orig)
			}
		}
		for k, v := range before {
			if syntheticKeys[k] {
				continue
			}
			if got, ok := out[k]; !ok || got != v {
				t.Fatalf("real label %q=%q lost (got %q, present=%v)", k, v, got, ok)
			}
		}

		again := filterLabels(out)
		if len(again) != len(out) || (out == nil) != (again == nil) {
			t.Fatalf("not idempotent: %#v -> %#v", out, again)
		}
		for k, v := range out {
			if got, ok := again[k]; !ok || got != v {
				t.Fatalf("not idempotent on %q: %q -> %q (present=%v)", k, v, got, ok)
			}
		}

		if out != nil {
			probe := "fuzz-added-key"
			for {
				if _, taken := before[probe]; !taken {
					break
				}
				probe += "+"
			}
			for k := range out {
				out[k] = "mutated"
			}
			out[probe] = "x"
			for k, v := range before {
				if attrs[k] != v {
					t.Fatalf("result aliases the input: %q is now %q", k, attrs[k])
				}
			}
			if _, ok := attrs[probe]; ok {
				t.Fatal("result aliases the input: added key leaked back")
			}
		}
	})
}

// fuzzLogsDaemon is a fake Docker daemon that records every container-logs
// request it receives and answers with one well-formed stdout frame.
type fuzzLogsDaemon struct {
	mu   sync.Mutex
	hits []fuzzLogsHit
}

type fuzzLogsHit struct {
	path     string
	rawQuery string
	query    url.Values
	queryErr error
}

func (d *fuzzLogsDaemon) reset() {
	d.mu.Lock()
	d.hits = nil
	d.mu.Unlock()
}

func (d *fuzzLogsDaemon) take() []fuzzLogsHit {
	d.mu.Lock()
	defer d.mu.Unlock()
	hits := d.hits
	d.hits = nil
	return hits
}

// fuzzLogsClient starts the fake daemon on a unix socket and returns a client
// pointed at it. The socket lives in a short temp path because unix socket
// paths are length limited.
func fuzzLogsClient() (*docker.Client, *fuzzLogsDaemon, func()) {
	dir, err := os.MkdirTemp("", "lk")
	if err != nil {
		panic(fmt.Sprintf("create temp dir: %v", err))
	}
	socketPath := filepath.Join(dir, "d.sock")
	listener, err := net.Listen("unix", socketPath)
	if err != nil {
		_ = os.RemoveAll(dir)
		panic(fmt.Sprintf("listen on unix socket: %v", err))
	}

	d := &fuzzLogsDaemon{}
	mux := http.NewServeMux()
	mux.HandleFunc("/version", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(docker.VersionResponse{Version: "26.0.0", APIVersion: "1.44"})
	})
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		q, qerr := url.ParseQuery(r.URL.RawQuery)
		d.mu.Lock()
		d.hits = append(d.hits, fuzzLogsHit{path: r.URL.EscapedPath(), rawQuery: r.URL.RawQuery, query: q, queryErr: qerr})
		d.mu.Unlock()

		payload := []byte("line\n")
		frame := make([]byte, 8, 8+len(payload))
		frame[0] = 1
		binary.BigEndian.PutUint32(frame[4:], uint32(len(payload)))
		frame = append(frame, payload...)
		w.Header().Set("Content-Type", "application/vnd.docker.multiplexed-stream")
		_, _ = w.Write(frame)
	})

	server := &http.Server{Handler: mux}
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = server.Serve(listener)
	}()
	cleanup := func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		_ = server.Shutdown(ctx)
		_ = listener.Close()
		<-done
		_ = os.RemoveAll(dir)
	}

	client, err := docker.NewClient(socketPath, 2)
	if err != nil {
		cleanup()
		panic(fmt.Sprintf("new docker client: %v", err))
	}
	return client, d, cleanup
}

var fuzzContainerRef = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.\-]{0,127}$`)

// FuzzGenericContainerLogsQuery drives GET /api/v1/containers/{id}/logs with an
// arbitrary path id and raw query string against a fake daemon, and checks
// that the handler:
//
//   - never panics and always answers with a valid HTTP status;
//   - answers 400 for a tail that is not a positive integer, without calling
//     the daemon;
//   - answers 400, without calling the daemon, for an id that is not a plain
//     container name or id, so an id cannot add path segments or query
//     parameters;
//   - otherwise makes exactly one daemon call, on /v1.44/containers/{id}/logs
//     with no extra path, whose query holds only stdout, stderr, tail, since,
//     until, follow and timestamps, each at most once;
//   - answers 400, without calling the daemon, when stdout and stderr are both
//     "false" or "0";
//   - forwards stdout=1 and stderr=1 for each stream not turned off that way, a
//     normalized tail, and since and until byte for byte, sets follow only when
//     the request asked for it, and never sets timestamps, which the generic
//     surface has no parameter for;
//   - never forwards a caller-supplied parameter it does not know, however it
//     is spelled.
//
// The file is self-contained on purpose: ClusterFuzzLite compiles only the
// _test.go file that declares the target, so helpers live here.
func FuzzGenericContainerLogsQuery(f *testing.F) {
	// The shim's F.Cleanup does nothing and it runs this function once per
	// input, so the daemon is torn down with a defer instead.
	client, daemon, cleanup := fuzzLogsClient()
	defer cleanup()
	a := New(client, "fuzz-agent")

	for _, seed := range [][2]string{
		{"container-1", ""},
		{"container-1", "tail=10"},
		{"container-1", "tail=0"},
		{"container-1", "tail=-5"},
		{"container-1", "tail=abc"},
		{"container-1", "tail=%2B7"},
		{"container-1", "tail=007"},
		{"container-1", "tail=99999999999999999999"},
		{"container-1", "tail="},
		{"container-1", "since=1h"},
		{"container-1", "since=2026-01-01T00:00:00Z&until=2026-01-02T00:00:00Z"},
		{"container-1", "since=not-a-time"},
		{"container-1", "since=%0d%0aX-Injected:%201"},
		{"container-1", "since=1h%26follow%3D1"},
		{"container-1", "since=a&since=b&tail=3&tail=zzz"},
		{"container-1", "follow=1"},
		{"container-1", "follow=true"},
		{"container-1", "follow=TRUE&timestamps=1"},
		{"container-1", "timestamps=1&stdout=0&stderr=0"},
		{"container-1", "stdout=0&details=1&bogus=x&Tail=5"},
		{"container-1", "stdout=false"},
		{"container-1", "stderr=false&stderr=1"},
		{"../etc/passwd", "stdout=false&stderr=false"},
		{"container-1", "tail=5;since=1h"},
		{"container-1", "tail=%zz&since=1h"},
		{"container-1", "%"},
		{"container-1", "&&&=&="},
		{"container-1", "\x00=\x00"},
		{"web.app_1-x", "tail=1"},
		{"../etc/passwd", ""},
		{"c/../json", "tail=1"},
		{"c/logs?follow=1", ""},
		{"c%2flogs", ""},
		{"c?stdout=0", ""},
		{"c#frag", ""},
		{"c d", ""},
		{"-leading", ""},
		{"", ""},
		{strings.Repeat("a", 128), ""},
		{strings.Repeat("a", 129), ""},
		{"c\r\nHost: evil", ""},
		{"\x00", "tail=1"},
	} {
		f.Add(seed[0], seed[1])
	}

	f.Fuzz(func(t *testing.T, id, rawQuery string) {
		req := httptest.NewRequest(http.MethodGet, "/api/v1/containers/x/logs", nil)
		req.URL.RawQuery = rawQuery
		req.SetPathValue("id", id)
		rec := httptest.NewRecorder()

		daemon.reset()
		func() {
			defer func() {
				// A mid-stream upstream failure aborts the response by design.
				// The fake daemon always sends a clean frame, so any panic is a bug.
				if r := recover(); r != nil {
					t.Fatalf("handler panicked for id=%q query=%q: %v", id, rawQuery, r)
				}
			}()
			a.handleContainerLogs(rec, req)
		}()
		hits := daemon.take()

		if rec.Code < 100 || rec.Code > 599 {
			t.Fatalf("invalid status %d for id=%q query=%q", rec.Code, id, rawQuery)
		}

		in := req.URL.Query()
		tail := in.Get("tail")
		follow := in.Get("follow") == "1" || in.Get("follow") == "true"

		if tail != "" {
			if n, err := strconv.Atoi(tail); err != nil || n <= 0 {
				if rec.Code != http.StatusBadRequest {
					t.Fatalf("tail=%q: status %d, want 400", tail, rec.Code)
				}
				if len(hits) != 0 {
					t.Fatalf("tail=%q reached the daemon: %#v", tail, hits)
				}
				return
			}
		}

		leftOut := func(key string) bool { v := in.Get(key); return v == "false" || v == "0" }
		noStdout, noStderr := leftOut("stdout"), leftOut("stderr")
		if noStdout && noStderr {
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("query=%q: status %d, want 400 with no streams", rawQuery, rec.Code)
			}
			if len(hits) != 0 {
				t.Fatalf("query=%q reached the daemon: %#v", rawQuery, hits)
			}
			return
		}

		if !fuzzContainerRef.MatchString(id) {
			if len(hits) != 0 {
				t.Fatalf("id=%q reached the daemon: %#v", id, hits)
			}
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("id=%q: status %d, want 400", id, rec.Code)
			}
			return
		}

		if len(hits) != 1 {
			t.Fatalf("id=%q query=%q: %d daemon calls, want 1", id, rawQuery, len(hits))
		}
		hit := hits[0]
		if hit.queryErr != nil {
			t.Fatalf("daemon got an unparseable query %q: %v", hit.rawQuery, hit.queryErr)
		}
		if want := "/v1.44/containers/" + id + "/logs"; hit.path != want {
			t.Fatalf("daemon path %q, want %q", hit.path, want)
		}
		if rec.Code != http.StatusOK {
			t.Fatalf("id=%q query=%q: status %d, want 200 from a healthy daemon", id, rawQuery, rec.Code)
		}

		allowed := map[string]bool{"stdout": true, "stderr": true, "tail": true, "since": true, "until": true, "follow": true, "timestamps": true}
		for k, vs := range hit.query {
			if !allowed[k] {
				t.Fatalf("daemon got unexpected parameter %q=%q (raw %q)", k, vs, hit.rawQuery)
			}
			if len(vs) != 1 {
				t.Fatalf("daemon got %q %d times: %q", k, len(vs), vs)
			}
		}

		check := func(key, want string, wantSet bool) {
			got, set := hit.query[key]
			if set != wantSet {
				t.Fatalf("%s set=%v, want %v (raw %q)", key, set, wantSet, hit.rawQuery)
			}
			if wantSet && got[0] != want {
				t.Fatalf("%s=%q, want %q (raw %q)", key, got[0], want, hit.rawQuery)
			}
		}
		check("stdout", "1", !noStdout)
		check("stderr", "1", !noStderr)
		check("timestamps", "", false)
		check("follow", "1", follow)
		wantTail := ""
		if tail != "" {
			n, _ := strconv.Atoi(tail)
			wantTail = strconv.Itoa(n)
		}
		check("tail", wantTail, tail != "")
		since, until := in.Get("since"), in.Get("until")
		check("since", since, since != "")
		check("until", until, until != "")

		if rec.Header().Get("Content-Type") != "text/plain; charset=utf-8" {
			t.Fatalf("content type %q", rec.Header().Get("Content-Type"))
		}
		if rec.Body.String() != "line\n" {
			t.Fatalf("body %q, want the demuxed payload", rec.Body.String())
		}
	})
}
