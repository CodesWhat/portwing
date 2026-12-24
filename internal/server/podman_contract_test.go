// SPDX-License-Identifier: MIT

package server

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/codeswhat/portwing/internal/adapter/drydock"
	"github.com/codeswhat/portwing/internal/audit"
	"github.com/codeswhat/portwing/internal/docker"
)

// podmanVersionBody is the shape Podman's Docker-compatible /version returns:
// the engine is listed under Components, and the top-level ApiVersion is the
// Docker API level it emulates.
const podmanVersionBody = `{
  "Platform": {"Name": "linux/amd64/fedora-43"},
  "Components": [
    {"Name": "Podman Engine", "Version": "5.7.0", "Details": {"APIVersion": "5.7.0", "Arch": "amd64", "GitCommit": "", "GoVersion": "go1.25.3", "KernelVersion": "6.17.4", "MinAPIVersion": "4.0.0", "Os": "linux"}},
    {"Name": "Conmon", "Version": "conmon version 2.1.13, commit: ", "Details": {"Package": "conmon-2.1.13-1.fc43.x86_64"}}
  ],
  "Version": "5.7.0",
  "ApiVersion": "1.41",
  "MinAPIVersion": "1.24",
  "GitCommit": "",
  "GoVersion": "go1.25.3",
  "Os": "linux",
  "Arch": "amd64",
  "KernelVersion": "6.17.4",
  "BuildTime": "2025-11-12T00:00:00Z"
}`

// podmanContainersBody mirrors Podman's compat /containers/json: Podman adds its own fields (Pod, PodName,
// IsInfra, Networks) that the agent must ignore.
const podmanContainersBody = `[{
  "Id": "b3f1c2d4e5a60718293a4b5c6d7e8f90112233445566778899aabbccddeeff00",
  "Names": ["web"],
  "Image": "docker.io/library/nginx:latest",
  "ImageID": "sha256:0a1b2c3d4e5f60718293a4b5c6d7e8f90112233445566778899aabbccddeeff0",
  "State": "running",
  "Status": "Up 3 minutes",
  "Created": 1765000000,
  "Labels": {"io.containers.autoupdate": "registry"},
  "Ports": [{"host_ip": "", "container_port": 80, "host_port": 8080, "range": 1, "protocol": "tcp", "PrivatePort": 80, "PublicPort": 8080, "Type": "tcp"}],
  "Mounts": [],
  "Pod": "",
  "PodName": "",
  "IsInfra": false,
  "Networks": ["podman"]
}]`

// podmanEvents are Podman's compat event lines: Type/Action/Actor plus the
// legacy status/id/from, a scope field, and Podman-specific attributes. This die
// carries only containerExitCode, the case that needs the fallback.
var podmanEvents = []string{
	`{"status":"start","id":"b3f1c2d4e5a6","from":"docker.io/library/nginx:latest","Type":"container","Action":"start","Actor":{"ID":"b3f1c2d4e5a6","Attributes":{"image":"docker.io/library/nginx:latest","name":"web","podId":"","PODMAN_SYSTEMD_UNIT":"web.service"}},"scope":"local","time":1765000100,"timeNano":1765000100123456789}`,
	`{"status":"die","id":"b3f1c2d4e5a6","from":"docker.io/library/nginx:latest","Type":"container","Action":"die","Actor":{"ID":"b3f1c2d4e5a6","Attributes":{"image":"docker.io/library/nginx:latest","name":"web","containerExitCode":"137"}},"scope":"local","time":1765000201,"timeNano":1765000201123456789}`,
}

// newFakePodman serves Podman's Docker-compatible API on a unix socket.
// /system/df answers in the legacy shape (a bare top-level object with
// LayersSize and a Containers array, no ImageUsage or BuildCacheUsage) that
// Arcane reported as breaking its parser; the agent only proxies it.
func newFakePodman(t *testing.T) string {
	t.Helper()
	sockPath, cleanup := shortSocketPath(t)
	t.Cleanup(cleanup)
	ln := newUnixListener(t, sockPath)

	mux := http.NewServeMux()
	handle := func(suffix string, h http.HandlerFunc) {
		mux.HandleFunc("/"+suffix, h)
		mux.HandleFunc("/v1.41/"+suffix, h)
	}
	handle("_ping", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Api-Version", "1.41")
		w.Header().Set("Libpod-Api-Version", "5.7.0")
		w.Header().Set("Server", "Libpod/5.7.0 (linux)")
		fmt.Fprint(w, "OK")
	})
	handle("version", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, podmanVersionBody)
	})
	handle("containers/json", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, podmanContainersBody)
	})
	handle("system/df", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"LayersSize":1024,"Images":[],"Containers":[],"Volumes":[]}`)
	})
	handle("events", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		for _, line := range podmanEvents {
			fmt.Fprintln(w, line)
		}
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		<-r.Context().Done()
	})

	srv := &http.Server{Handler: mux}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		_ = srv.Shutdown(ctx)
	})
	return sockPath
}

func TestPodmanContractInventoryEventsProxy(t *testing.T) {
	t.Parallel()

	client, err := docker.NewClient(newFakePodman(t), 5)
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}

	t.Run("version and ping", func(t *testing.T) {
		if got := client.GetAPIVersion(); got != "v1.41" {
			t.Fatalf("negotiated api version = %q, want v1.41", got)
		}
		ver, err := client.GetVersion(context.Background())
		if err != nil || ver != "5.7.0" {
			t.Fatalf("GetVersion = %q, %v; want 5.7.0", ver, err)
		}
		if err := client.Ping(context.Background()); err != nil {
			t.Fatalf("Ping: %v", err)
		}
	})

	t.Run("inventory", func(t *testing.T) {
		list, err := client.ListContainers(context.Background(), true)
		if err != nil {
			t.Fatalf("ListContainers: %v", err)
		}
		if len(list) != 1 {
			t.Fatalf("got %d containers, want 1", len(list))
		}
		c := list[0]
		if c.State != "running" || len(c.Names) != 1 || c.Names[0] != "web" {
			t.Fatalf("unexpected container: %+v", c)
		}
		if len(c.Ports) != 1 || c.Ports[0].PrivatePort != 80 || c.Ports[0].PublicPort != 8080 {
			t.Fatalf("ports not decoded: %+v", c.Ports)
		}
	})

	t.Run("events", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		ch, err := docker.NewEventStream(client).Subscribe(ctx)
		if err != nil {
			t.Fatalf("Subscribe: %v", err)
		}

		var got []docker.DockerEvent
		for len(got) < 2 {
			select {
			case ev, ok := <-ch:
				if !ok {
					t.Fatalf("channel closed after %d events", len(got))
				}
				got = append(got, ev)
			case <-ctx.Done():
				t.Fatalf("timed out after %d events", len(got))
			}
		}
		if got[0].Action != "start" || got[0].ContainerID() != "b3f1c2d4e5a6" {
			t.Fatalf("first event = %+v", got[0])
		}
		if got[1].Action != "die" {
			t.Fatalf("second event action = %q, want die", got[1].Action)
		}

		start, ok := drydock.ContainerEventFromDocker(got[0])
		if !ok || start.Name != "web" || start.Action != "start" {
			t.Fatalf("start mapping = %+v, %v", start, ok)
		}
		die, ok := drydock.ContainerEventFromDocker(got[1])
		if !ok || die.ExitCode == nil || *die.ExitCode != 137 {
			t.Fatalf("die must carry Podman's containerExitCode, got %+v", die)
		}
	})

	t.Run("proxy", func(t *testing.T) {
		auditor, closeAudit, _ := audit.New("", 0)
		defer closeAudit()
		s := &Server{dockerClient: client, rateLimiter: NewRateLimiter(), auditor: auditor}
		defer s.rateLimiter.Stop()

		for _, path := range []string{"/v1.41/containers/json", "/containers/json", "/version", "/system/df"} {
			rec := httptest.NewRecorder()
			s.handleDockerProxy(rec, httptest.NewRequest(http.MethodGet, path, nil))
			if rec.Code != http.StatusOK {
				t.Fatalf("GET %s: status %d, body %s", path, rec.Code, rec.Body.String())
			}
		}

		rec := httptest.NewRecorder()
		s.handleDockerProxy(rec, httptest.NewRequest(http.MethodGet, "/system/df", nil))
		if !strings.Contains(rec.Body.String(), `"LayersSize":1024`) {
			t.Fatalf("legacy df body not passed through verbatim: %s", rec.Body.String())
		}
	})
}
