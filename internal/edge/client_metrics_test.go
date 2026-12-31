// SPDX-License-Identifier: MIT

package edge

import (
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/codeswhat/portwing/internal/config"
	"github.com/codeswhat/portwing/internal/docker"
)

func TestEdgeMetricsDockerDiskUsage(t *testing.T) {
	t.Parallel()

	for _, tt := range []struct {
		name      string
		skip      bool
		wantCalls int32
	}{
		{name: "scrapes share a sample", wantCalls: 1},
		{name: "skip disables Docker disk metrics", skip: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			var dfCalls atomic.Int32
			mux := http.NewServeMux()
			mux.HandleFunc("/version", func(w http.ResponseWriter, _ *http.Request) {
				_, _ = io.WriteString(w, `{"ApiVersion":"1.56"}`)
			})
			mux.HandleFunc("/v1.56/containers/json", func(w http.ResponseWriter, _ *http.Request) {
				_, _ = io.WriteString(w, `[]`)
			})
			mux.HandleFunc("/v1.56/system/df", func(w http.ResponseWriter, _ *http.Request) {
				dfCalls.Add(1)
				_, _ = io.WriteString(w, `{"VolumeUsage":{"Reclaimable":1024}}`)
			})
			dir, err := os.MkdirTemp("", "lk")
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = os.RemoveAll(dir) })
			socket := filepath.Join(dir, "d.sock")
			listener, err := net.Listen("unix", socket)
			if err != nil {
				t.Fatal(err)
			}
			daemon := &http.Server{Handler: mux}
			go func() { _ = daemon.Serve(listener) }()
			t.Cleanup(func() { _ = daemon.Close() })

			client, err := docker.NewClient(socket, 2)
			if err != nil {
				t.Fatal(err)
			}
			edge := NewClient(&config.Config{BindAddress: "127.0.0.1", Port: "0", SkipDFCollection: tt.skip}, client, nil, nil)
			edge.startHealthServer()
			t.Cleanup(func() {
				_ = edge.healthServer.Close()
				<-edge.healthServerDone
			})

			for range 2 {
				response := httptest.NewRecorder()
				edge.healthServer.Handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "http://localhost/metrics", nil))
				if response.Code != http.StatusOK {
					t.Fatalf("/metrics returned %d, want 200", response.Code)
				}
				const sample = "portwing_docker_disk_reclaimable_bytes{type=\"volume\"} 1024\n"
				if got := strings.Contains(response.Body.String(), sample); got == tt.skip {
					t.Errorf("scrape contains disk usage sample: %t, want %t", got, !tt.skip)
				}
			}
			if got := dfCalls.Load(); got != tt.wantCalls {
				t.Errorf("disk usage calls = %d, want %d", got, tt.wantCalls)
			}
		})
	}
}
