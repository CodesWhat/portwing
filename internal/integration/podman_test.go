// SPDX-License-Identifier: MIT

//go:build integration

package integration

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"testing"
	"time"
)

// podmanImage is fully qualified because a stock Podman install has no
// unqualified-search registries configured.
const podmanImage = "docker.io/library/alpine:3.20"

const (
	// podmanCmdTimeout bounds each podman subprocess so a stalled one can't hang the test.
	podmanCmdTimeout  = 60 * time.Second
	podmanPullTimeout = 3 * time.Minute
	// podmanReadyTimeout is the budget for the event subscription to go live.
	podmanReadyTimeout = 30 * time.Second
	// podmanSSETimeout covers readiness plus every event assertion.
	podmanSSETimeout = 120 * time.Second
)

// requirePodman skips unless the Podman job opted in. The job points
// PORTWING_TEST_DOCKER_SOCKET at the rootful Podman socket, so every server
// these tests start talks to Podman, not the runner's dockerd.
func requirePodman(t *testing.T) {
	t.Helper()
	if os.Getenv("PORTWING_PODMAN_INTEGRATION") != "1" {
		t.Skip("PORTWING_PODMAN_INTEGRATION=1 not set; skipping Podman tests")
	}
}

// podmanRun starts a detached container through the rootful Podman CLI and
// returns its full ID. The CLI needs sudo for the rootful store; the socket
// the server uses reaches the same store.
func podmanRun(t *testing.T, args ...string) (id string, cleanup func()) {
	return podmanRunCtx(context.Background(), t, args...)
}

// podmanRunCtx is podmanRun with the call also bounded by parent's deadline.
func podmanRunCtx(parent context.Context, t *testing.T, args ...string) (id string, cleanup func()) {
	t.Helper()
	full := append([]string{"podman", "run", "-d"}, args...)
	ctx, cancel := context.WithTimeout(parent, podmanCmdTimeout)
	defer cancel()
	out, err := exec.CommandContext(ctx, "sudo", full...).CombinedOutput()
	if err != nil {
		t.Fatalf("podman run: %v\n%s", err, out)
	}
	// Podman can print pull progress ahead of the ID; the ID is the last line.
	lines := strings.Split(strings.TrimSpace(string(out)), "\n")
	id = strings.TrimSpace(lines[len(lines)-1])
	return id, func() {
		rmCtx, rmCancel := context.WithTimeout(context.Background(), podmanCmdTimeout)
		defer rmCancel()
		exec.CommandContext(rmCtx, "sudo", "podman", "rm", "-f", id).Run() //nolint:errcheck
	}
}

// prePullPodmanImage pulls the test image up front, so a slow first pull
// doesn't eat the event-readiness or SSE budgets.
func prePullPodmanImage(t *testing.T) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), podmanPullTimeout)
	defer cancel()
	if out, err := exec.CommandContext(ctx, "sudo", "podman", "pull", podmanImage).CombinedOutput(); err != nil {
		t.Fatalf("podman pull: %v\n%s", err, out)
	}
}

type podmanSSEEvent struct {
	Type string `json:"type"`
	Data struct {
		ContainerID string `json:"containerId"`
		Action      string `json:"action"`
		ExitCode    *int   `json:"exitCode"`
	} `json:"data"`
}

// waitForPodmanEvents blocks until a container event reaches the stream,
// starting a throwaway container each attempt so a subscription that was not
// ready for the first one still gets a later one. It fails after a deadline.
func waitForPodmanEvents(t *testing.T, events <-chan podmanSSEEvent) {
	t.Helper()
	readyCtx, cancelReady := context.WithTimeout(context.Background(), podmanReadyTimeout)
	defer cancelReady()
	deadline := readyCtx.Done()
	for {
		_, cleanup := podmanRunCtx(readyCtx, t, podmanImage, "true")
		attempt := time.After(5 * time.Second)
	wait:
		for {
			select {
			case _, ok := <-events:
				cleanup()
				if !ok {
					t.Fatal("event stream closed before it became ready")
				}
				return
			case <-attempt:
				cleanup()
				break wait
			case <-deadline:
				cleanup()
				t.Fatal("Portwing's Podman event subscription never became ready")
			}
		}
	}
}

// TestPodmanInventoryEventsExecProxy runs the agent against a real rootful
// Podman socket: inventory lists a started container, the event stream carries
// start and a die with the exit code, exec output comes back through the hijack
// proxy, /version and /system/df pass through, the native libpod API is refused
// and DISABLE_EXEC holds for a Podman-style version prefix.
func TestPodmanInventoryEventsExecProxy(t *testing.T) {
	requirePodman(t)
	base, stopServer := startServer(t)
	defer stopServer()

	prePullPodmanImage(t)

	// Subscribe before any container starts so start and die can't be missed.
	ctx, cancel := context.WithTimeout(context.Background(), podmanSSETimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+"/api/events", nil)
	if err != nil {
		t.Fatalf("NewRequest SSE: %v", err)
	}
	req.Header.Set("Authorization", "Bearer "+testToken)
	req.Header.Set("Accept", "text/event-stream")
	resp, err := http.DefaultClient.Do(req) //nolint:bodyclose // closed by the defer below; bodyclose loses it in the reader goroutine
	if err != nil {
		t.Fatalf("GET /api/events: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /api/events: got %d, want 200", resp.StatusCode)
	}
	done := make(chan struct{})
	defer close(done)
	events := make(chan podmanSSEEvent, 64)
	go func() {
		defer close(events)
		sc := bufio.NewScanner(resp.Body)
		sc.Buffer(make([]byte, 0, 64*1024), 1<<20)
		for sc.Scan() {
			payload, ok := strings.CutPrefix(sc.Text(), "data:")
			if !ok {
				continue
			}
			var ev podmanSSEEvent
			if json.Unmarshal([]byte(payload), &ev) == nil && ev.Type == "dd:container-event" {
				select {
				case events <- ev:
				case <-done:
					return
				}
			}
		}
	}()

	// Portwing's upstream Podman subscription starts after the SSE stream
	// opens and nothing signals when it is live, so run throwaway containers
	// until one of their events comes through. Only then start the real ones.
	waitForPodmanEvents(t, events)

	// A short-lived container exits 7 so the die event has a known code.
	shortID, cleanupShort := podmanRun(t, podmanImage, "sh", "-c", "sleep 3; exit 7")
	defer cleanupShort()
	longID, cleanupLong := podmanRun(t, podmanImage, "sleep", "300")
	defer cleanupLong()

	t.Run("inventory", func(t *testing.T) {
		deadline := time.Now().Add(startupMax)
		for time.Now().Before(deadline) {
			resp := get(t, base, "/api/containers")
			var containers []map[string]any
			err := json.NewDecoder(resp.Body).Decode(&containers)
			resp.Body.Close()
			if resp.StatusCode != http.StatusOK || err != nil {
				t.Fatalf("GET /api/containers: status %d, decode err %v", resp.StatusCode, err)
			}
			for _, c := range containers {
				if id, _ := c["id"].(string); id == longID {
					return
				}
			}
			time.Sleep(250 * time.Millisecond)
		}
		t.Fatalf("container %s not in /api/containers within %s", longID[:12], startupMax)
	})

	t.Run("events", func(t *testing.T) {
		var sawStart bool
		timeout := time.After(45 * time.Second)
		for {
			select {
			case ev, ok := <-events:
				if !ok {
					t.Fatal("event stream closed before die arrived")
				}
				if !strings.HasPrefix(shortID, ev.Data.ContainerID) || ev.Data.ContainerID == "" {
					continue
				}
				switch ev.Data.Action {
				case "start":
					sawStart = true
				case "die":
					if !sawStart {
						t.Error("die arrived before start")
					}
					if ev.Data.ExitCode == nil || *ev.Data.ExitCode != 7 {
						t.Fatalf("die exit code = %v, want 7", ev.Data.ExitCode)
					}
					return
				}
			case <-timeout:
				t.Fatalf("no die event for %s (sawStart=%v)", shortID[:12], sawStart)
			}
		}
	})

	t.Run("exec", func(t *testing.T) {
		createBody := `{"AttachStdout":true,"AttachStderr":true,"Tty":false,"Cmd":["echo","portwing-podman-exec"]}`
		creq, err := http.NewRequest(http.MethodPost, base+"/containers/"+longID+"/exec", strings.NewReader(createBody))
		if err != nil {
			t.Fatalf("new request: %v", err)
		}
		creq.Header.Set("Authorization", "Bearer "+testToken)
		creq.Header.Set("Content-Type", "application/json")
		cresp, err := http.DefaultClient.Do(creq)
		if err != nil {
			t.Fatalf("create exec: %v", err)
		}
		raw, _ := io.ReadAll(cresp.Body)
		cresp.Body.Close()
		var created struct{ ID string }
		if err := json.Unmarshal(raw, &created); err != nil || created.ID == "" {
			t.Fatalf("create exec: status %d body %s", cresp.StatusCode, raw)
		}

		addr := strings.TrimPrefix(base, "http://")
		conn, err := net.Dial("tcp", addr)
		if err != nil {
			t.Fatalf("dial Portwing: %v", err)
		}
		defer conn.Close()
		startBody := `{"Detach":false,"Tty":false}`
		rawReq := "POST /exec/" + created.ID + "/start HTTP/1.1\r\nHost: " + addr + "\r\n" +
			"Authorization: Bearer " + testToken + "\r\n" +
			"Connection: Upgrade\r\nUpgrade: tcp\r\nContent-Type: application/json\r\n" +
			"Content-Length: " + strconv.Itoa(len(startBody)) + "\r\n\r\n" + startBody
		if _, err := io.WriteString(conn, rawReq); err != nil {
			t.Fatalf("write exec start: %v", err)
		}
		_ = conn.SetReadDeadline(time.Now().Add(15 * time.Second))
		br := bufio.NewReader(conn)
		hr, err := http.ReadResponse(br, nil)
		if err != nil {
			t.Fatalf("read exec start response: %v", err)
		}
		defer hr.Body.Close()
		t.Logf("exec start status = %d", hr.StatusCode)
		if hr.StatusCode != http.StatusSwitchingProtocols && hr.StatusCode != http.StatusOK {
			t.Fatalf("exec start status = %d, want 101 or 200", hr.StatusCode)
		}
		// The stream is multiplexed with 8-byte frame headers; the payload is
		// still contiguous, so a substring match is enough.
		var out bytes.Buffer
		_, _ = io.Copy(&out, br)
		if !bytes.Contains(out.Bytes(), []byte("portwing-podman-exec")) {
			t.Fatalf("exec output missing marker, got %q", out.String())
		}
	})

	t.Run("proxy", func(t *testing.T) {
		resp := get(t, base, "/version")
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("GET /version: %d %s", resp.StatusCode, body)
		}
		if !bytes.Contains(body, []byte("Podman")) {
			t.Fatalf("/version is not Podman's: %.300s", body)
		}

		resp = get(t, base, "/system/df")
		body, _ = io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK || !json.Valid(body) {
			t.Fatalf("GET /system/df: %d %.300s", resp.StatusCode, body)
		}

		resp = get(t, base, "/containers/json")
		body, _ = io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK || !bytes.Contains(body, []byte(longID)) {
			t.Fatalf("GET /containers/json: %d, container %s missing", resp.StatusCode, longID[:12])
		}
	})

	t.Run("libpod refused", func(t *testing.T) {
		for _, path := range []string{"/libpod/info", "/v5.0.0/libpod/info"} {
			resp := get(t, base, path)
			requireRefusal(t, resp, "unsupported_api")
			resp.Body.Close()
		}
	})

	t.Run("exec disabled", func(t *testing.T) {
		noExec, stopNoExec := startServerWithEnv(t, []string{"DISABLE_EXEC=true"}, testToken)
		defer stopNoExec()

		req, err := http.NewRequest(http.MethodPost, noExec+"/v5.0.0-dev/containers/"+longID+"/exec",
			strings.NewReader(`{"AttachStdout":true,"Cmd":["true"]}`))
		if err != nil {
			t.Fatalf("new request: %v", err)
		}
		req.Header.Set("Authorization", "Bearer "+testToken)
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("create exec: %v", err)
		}
		requireRefusal(t, resp, "capability_disabled")
		resp.Body.Close()

		resp = get(t, noExec, "/containers/json")
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK || !bytes.Contains(body, []byte(longID)) {
			t.Fatalf("GET /containers/json with exec disabled: %d, container %s missing", resp.StatusCode, longID[:12])
		}
	})
}

const (
	// podmanStreamTimeout bounds the whole life of one opened stream or request.
	podmanStreamTimeout = 60 * time.Second
	// podmanSecondDocWait is how long to wait for a stream's second document.
	// Podman sends stats every 5s by default.
	podmanSecondDocWait = 15 * time.Second
	// podmanSlotFreeWait bounds the wait for a closed stream to free its slot.
	podmanSlotFreeWait = 15 * time.Second
	podmanStreamBusy   = "agent busy: too many concurrent streams"
)

// TestPodmanStreamSlots checks, with a stream limit of one, that every top and
// stats spelling a real Podman streams takes the slot, and that plain top and a
// one-shot stats read don't need it. A spelling this Podman doesn't stream is
// logged, not failed, but at least one of each route must stream.
func TestPodmanStreamSlots(t *testing.T) {
	requirePodman(t)
	prePullPodmanImage(t)
	base, stopServer := startServerWithEnv(t, []string{"MAX_STREAM_SESSIONS=1"}, testToken)
	defer stopServer()

	id, cleanup := podmanRun(t, podmanImage, "sleep", "600")
	defer cleanup()

	// Podman picks its libpod query decoder for a container with this name. An
	// earlier run may have left one behind.
	rmCtx, rmCancel := context.WithTimeout(context.Background(), podmanCmdTimeout)
	defer rmCancel()
	if out, err := exec.CommandContext(rmCtx, "sudo", "podman", "rm", "-f", "--ignore", "libpod").CombinedOutput(); err != nil {
		t.Fatalf("remove leftover libpod container: %v\n%s", err, out)
	}
	_, cleanupLibpod := podmanRun(t, "--name", "libpod", podmanImage, "sleep", "600")
	defer cleanupLibpod()

	top := "/containers/" + id + "/top"
	stats := "/containers/" + id + "/stats"
	cases := []struct {
		name, route, path string
	}{
		{"top stream=true", "top", top + "?stream=true&delay=1"},
		{"top stream=yes", "top", top + "?stream=yes&delay=1"},
		{"top Stream=1", "top", top + "?Stream=1&delay=1"},
		{"stats repeated stream", "stats", stats + "?stream=false&stream=true"},
		{"stats mixed case Stream", "stats", stats + "?stream=false&Stream=true"},
		{"stats empty stream on libpod", "stats", "/containers/libpod/stats?stream="},
	}

	streamed := map[string]int{}
	var held string
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			waitPodmanStreamSlot(t, base, id)
			isStream, closeStream := openPodmanStream(t, base, tc.path)
			defer closeStream()
			if !isStream {
				t.Logf("NOT STREAMED by this Podman: %s", tc.path)
				return
			}
			t.Logf("STREAMED: %s", tc.path)
			streamed[tc.route]++
			if held == "" {
				held = tc.path
			}
			requirePodmanStreamBusy(t, base, id)
		})
	}
	for _, route := range []string{"top", "stats"} {
		if streamed[route] == 0 {
			t.Errorf("Podman streamed no %s spelling, so the slot was never tested for it", route)
		}
	}

	t.Run("single reads need no slot", func(t *testing.T) {
		if held == "" {
			t.Fatal("no spelling streamed, nothing can hold the slot")
		}
		waitPodmanStreamSlot(t, base, id)
		isStream, closeStream := openPodmanStream(t, base, held)
		defer closeStream()
		if !isStream {
			t.Fatalf("%s streamed before but not now", held)
		}
		requirePodmanStreamBusy(t, base, id)
		for _, path := range []string{top, stats + "?stream=false&one-shot=true"} {
			status, body := getPodmanBounded(t, base, path)
			if status != http.StatusOK || !json.Valid(body) {
				t.Errorf("GET %s with the slot held: %d %.300s, want 200 and one JSON document", path, status, body)
			}
		}
		// The slot was held for the whole of both reads.
		requirePodmanStreamBusy(t, base, id)
	})
}

// openPodmanStream opens path and reports whether Podman streams it: a second
// JSON document arrives, or the body is still open after podmanSecondDocWait. The
// response stays open until closeStream is called. A status other than 200 is
// not a stream, except 503, which means the slot was not free.
func openPodmanStream(t *testing.T, base, path string) (streamed bool, closeStream func()) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), podmanStreamTimeout)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+path, nil)
	if err != nil {
		cancel()
		t.Fatalf("NewRequest GET %s: %v", path, err)
	}
	req.Header.Set("Authorization", "Bearer "+testToken)
	resp, err := http.DefaultClient.Do(req) //nolint:bodyclose // closed by closeStream, or before failing
	if err != nil {
		cancel()
		t.Fatalf("GET %s: %v", path, err)
	}
	abort := func() {
		cancel()
		resp.Body.Close()
	}
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
		abort()
		if resp.StatusCode == http.StatusServiceUnavailable {
			t.Fatalf("GET %s: 503 %s", path, body)
		}
		t.Logf("GET %s: status %d %s", path, resp.StatusCode, body)
		return false, func() {}
	}
	dec := json.NewDecoder(resp.Body)
	var doc json.RawMessage
	if err := dec.Decode(&doc); err != nil {
		abort()
		t.Fatalf("GET %s: read first document: %v", path, err)
	}

	second := make(chan error, 1)
	done := make(chan struct{})
	go func() {
		defer close(done)
		var next json.RawMessage
		second <- dec.Decode(&next)
	}()
	closeStream = func() {
		cancel()
		<-done
		resp.Body.Close()
	}
	select {
	case err := <-second:
		if err == nil {
			return true, closeStream
		}
		if !errors.Is(err, io.EOF) {
			closeStream()
			t.Fatalf("GET %s: read second document: %v", path, err)
		}
		return false, closeStream
	case <-time.After(podmanSecondDocWait):
		return true, closeStream
	}
}

// getPodmanBounded performs a GET that must finish within podmanStreamTimeout
// and returns its status and body.
func getPodmanBounded(t *testing.T, base, path string) (int, []byte) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), podmanStreamTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+path, nil)
	if err != nil {
		t.Fatalf("NewRequest GET %s: %v", path, err)
	}
	req.Header.Set("Authorization", "Bearer "+testToken)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("GET %s: %v", path, err)
	}
	defer resp.Body.Close()
	// A refused request is answered with a short body, and a success here is
	// expected to end. A stream that slips through trips the context deadline.
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		t.Fatalf("GET %s: read body: %v", path, err)
	}
	return resp.StatusCode, body
}

// requirePodmanStreamBusy fails unless a second stream is refused for want of a
// slot. It only reads the status and a short body, so a wrongly admitted stream
// is closed, not drained.
func requirePodmanStreamBusy(t *testing.T, base, id string) {
	t.Helper()
	path := "/containers/" + id + "/stats"
	ctx, cancel := context.WithTimeout(context.Background(), podmanSlotFreeWait)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+path, nil)
	if err != nil {
		t.Fatalf("NewRequest GET %s: %v", path, err)
	}
	req.Header.Set("Authorization", "Bearer "+testToken)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("GET %s: %v", path, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("second stream: status %d, want 503", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1024))
	if err != nil || !strings.Contains(string(body), podmanStreamBusy) {
		t.Fatalf("second stream: body %q, error %v; want %q", body, err, podmanStreamBusy)
	}
}

// waitPodmanStreamSlot waits until the stream slot is free. An archive download
// takes a slot and ends by itself, releasing it before the body is complete.
func waitPodmanStreamSlot(t *testing.T, base, id string) {
	t.Helper()
	path := "/containers/" + id + "/archive?path=/etc/hostname"
	deadline := time.Now().Add(podmanSlotFreeWait)
	for {
		status, body := getPodmanBounded(t, base, path)
		if status == http.StatusOK {
			return
		}
		if status != http.StatusServiceUnavailable || time.Now().After(deadline) {
			t.Fatalf("stream slot not free: GET %s: %d %.300s", path, status, body)
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// requireRefusal fails unless resp is a 403 carrying code. The caller closes
// the body.
func requireRefusal(t *testing.T, resp *http.Response, code string) {
	t.Helper()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("%s: read body: %v", resp.Request.URL.Path, err)
	}
	var refusal struct {
		Code string `json:"code"`
	}
	if resp.StatusCode != http.StatusForbidden || json.Unmarshal(body, &refusal) != nil || refusal.Code != code {
		t.Fatalf("%s: got %d %.300s, want 403 with code %s", resp.Request.URL.Path, resp.StatusCode, body, code)
	}
}
