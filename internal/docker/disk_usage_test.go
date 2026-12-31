// SPDX-License-Identifier: MIT

package docker

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
)

func TestDiskReclaimable(t *testing.T) {
	t.Parallel()

	// API 1.52 can include old rows alongside the summaries. Shared image
	// layers and other details in those rows must not enter the aggregate.
	tests := []struct {
		name    string
		version string
		status  int
		body    string
		cutBody bool
		cancel  bool
		want    DiskReclaimableBytes
		wantErr string
	}{
		{
			name: "Docker summaries with legacy rows", version: "v1.52",
			body: `{"LayersSize":9000,"Images":[{"Size":9000,"SharedSize":4000}],
				"ImageUsage":{"Reclaimable":1234},"ContainerUsage":{"Reclaimable":12},
				"VolumeUsage":{"Reclaimable":0},"BuildCacheUsage":{"Reclaimable":56}}`,
			want: DiskReclaimableBytes{Images: new(int64(1234)), Containers: new(int64(12)), Volumes: new(int64(0)), BuildCache: new(int64(56))},
		},
		{
			name: "legacy engine is skipped", version: "v1.51",
		},
		{
			name: "compatibility endpoint omits summaries", version: "v1.56",
			body: `{"LayersSize":90,"Images":[{"Size":90}],"VolumeUsage":null}`,
		},
		{
			name: "partial summaries", version: "v1.56",
			body: `{"ImageUsage":{"TotalSize":412},"VolumeUsage":{"Reclaimable":23}}`,
			want: DiskReclaimableBytes{Volumes: new(int64(23))},
		},
		{
			name: "daemon error", version: "v1.54", status: http.StatusForbidden,
			wantErr: "HTTP 403",
		},
		{
			name: "request canceled", version: "v1.54", cancel: true,
			wantErr: "request Docker disk usage",
		},
		{
			name: "response interrupted", version: "v1.54", cutBody: true, body: `{}`,
			wantErr: "read Docker disk usage",
		},
		{
			name: "invalid JSON", version: "v1.54", body: `{"VolumeUsage":{"Reclaimable":0}}{`,
			wantErr: "decode Docker disk usage",
		},
		{
			name: "oversized response", version: "v1.54", body: strings.Repeat(" ", maxDiskUsageResponse+1),
			wantErr: "response exceeds",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			var calls atomic.Int32
			daemon := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				wantURL := fmt.Sprintf("/%s/system/df?verbose=false", tt.version)
				if r.Method != http.MethodGet || r.URL.RequestURI() != wantURL {
					t.Errorf("request = %s %s, want GET %s", r.Method, r.URL.RequestURI(), wantURL)
				}
				if tt.status != 0 {
					w.WriteHeader(tt.status)
					return
				}
				if tt.cutBody {
					w.Header().Set("Content-Length", "100")
				}
				_, _ = io.WriteString(w, tt.body)
			}))
			defer daemon.Close()

			client := newTestClient(daemon)
			client.apiVersion = tt.version
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			if tt.cancel {
				cancel()
			}
			got, err := client.DiskReclaimable(ctx)
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("error = %v, want %q", err, tt.wantErr)
				}
			} else if err != nil || !reflect.DeepEqual(got, tt.want) {
				t.Fatalf("usage = %+v, err = %v, want %+v", got, err, tt.want)
			}
			wantCalls := int32(1)
			if tt.version == "v1.51" || tt.cancel {
				wantCalls = 0
			}
			if calls.Load() != wantCalls {
				t.Fatalf("disk usage calls = %d, want %d", calls.Load(), wantCalls)
			}
		})
	}
}
