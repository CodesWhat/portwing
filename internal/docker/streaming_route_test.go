// SPDX-License-Identifier: MIT

package docker

import (
	"net/http"
	"testing"
	"time"
)

// TestStreamingClassifiesRealRoutesOnly pins that streaming is decided from
// the daemon's route shape, not a path suffix: a volume, network or container
// named like a streaming action is an ordinary call and keeps its deadline.
func TestStreamingClassifiesRealRoutesOnly(t *testing.T) {
	t.Parallel()

	for _, prefix := range []string{"", "/v1.47"} {
		for _, tc := range []struct {
			method string
			path   string
			want   bool
		}{
			// Names that collide with a streaming action are not streams.
			{"GET", "/volumes/logs", false},
			{"GET", "/volumes/events", false},
			{"GET", "/networks/stats", false},
			{"GET", "/networks/attach", false},
			{"DELETE", "/volumes/logs", false},
			{"GET", "/containers/logs/json", false},
			{"GET", "/volumes/build", false},
			{"GET", "/networks/export", false},
			{"GET", "/plugins/create", false},
			{"GET", "/volumes/get", false},
			{"GET", "/exec/start", false},
			{"GET", "/volumes/services", false},
			{"GET", "/volumes/tasks", false},

			// Real streaming routes.
			{"GET", "/events?since=1", true},
			{"GET", "/containers/abc/logs?follow=1", true},
			{"GET", "/containers/webapp/db/logs", true},
			{"GET", "/containers/logs/logs", true},
			{"GET", "/services/web/logs", true},
			{"GET", "/tasks/abc/logs", true},
			{"GET", "/containers/abc/stats", true},
			{"GET", "/containers/abc/stats?stream=false", false},
			{"POST", "/containers/abc/attach", true},
			{"GET", "/containers/abc/attach/ws", true},
			{"GET", "/containers/abc/export", true},
			{"GET", "/images/get?names=nginx", true},
			{"GET", "/images/nginx/get", true},
			{"GET", "/images/library/nginx/get", true},
			{"POST", "/images/create?fromImage=nginx", true},
			{"POST", "/images/nginx/push", true},
			{"POST", "/build", true},
			{"POST", "/exec/abc/start", true},
			{"GET", "/containers/abc/archive?path=/", true},
			{"PUT", "/containers/abc/archive?path=/", false},
		} {
			path := prefix + tc.path
			t.Run(tc.method+path, func(t *testing.T) {
				t.Parallel()
				if got := IsStreamingRequest(tc.method, path); got != tc.want {
					t.Fatalf("IsStreamingRequest(%s, %q) = %v, want %v", tc.method, path, got, tc.want)
				}
			})
		}
	}
}

// TestVolumeNamedLogsKeepsRequestDeadline follows /volumes/logs through both
// classifiers the proxy applies: not a stream, so it gets the normal deadline.
func TestVolumeNamedLogsKeepsRequestDeadline(t *testing.T) {
	t.Parallel()

	def := 30 * time.Second
	for _, path := range []string{"/volumes/logs", "/v1.47/volumes/logs", "/v1.47/networks/stats"} {
		if IsStreamingRequest(http.MethodGet, path) {
			t.Fatalf("IsStreamingRequest(GET, %q) = true, want false", path)
		}
		got, explicit := RequestDeadline(http.MethodGet, path, 0, false, def)
		if got != def || explicit {
			t.Fatalf("RequestDeadline(GET, %q) = %v, %v; want %v, false", path, got, explicit, def)
		}
	}
}
