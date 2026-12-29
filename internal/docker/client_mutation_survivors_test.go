// SPDX-License-Identifier: MIT

package docker

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// A follow read has no idle watchdog, so a non-200 answer has nothing to stop
// and must come back as a docker error rather than a nil dereference.
func TestGetContainerLogs_FollowDockerErrorHasNoIdleWatchdog(t *testing.T) {
	t.Parallel()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "no such container", http.StatusNotFound)
	}))
	defer srv.Close()

	c := newTestClient(srv)
	rc, err := c.GetContainerLogs(context.Background(), "abc123", LogOptions{Follow: true})
	if err == nil {
		_ = rc.Close()
		t.Fatal("expected error on 404, got nil")
	}
	if !strings.Contains(err.Error(), "no such container") {
		t.Fatalf("error = %v, want the docker error body", err)
	}
}
