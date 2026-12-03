// SPDX-License-Identifier: MIT

package drydock

import (
	"context"
	"net/http"
	"strings"
	"testing"
)

// A failed initial inventory is logged, not returned, and a successful one is
// not logged as a failure. Not parallel: it swaps the default logger.
func TestOnConnectLogsInitialSyncFailureOnly(t *testing.T) {
	const failed = "initial container sync failed"

	t.Run("failure is logged", func(t *testing.T) {
		sink := captureDebugLogs(t)
		client, shutdown := newErrorDockerServer(t, http.StatusInternalServerError, http.StatusInternalServerError)
		defer shutdown()

		a := NewAdapter(client, "test-agent", AgentInfo{})
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		if err := a.OnConnect(ctx, &collectingSender{}); err != nil {
			t.Fatalf("OnConnect: %v", err)
		}
		if !strings.Contains(sink.String(), failed) {
			t.Fatalf("log output has no %q record:\n%s", failed, sink.String())
		}
	})

	t.Run("success is silent", func(t *testing.T) {
		sink := captureDebugLogs(t)
		client, _, shutdown := newRouteTestDockerClient(t)
		defer shutdown()

		a := NewAdapter(client, "test-agent", AgentInfo{})
		if err := a.OnConnect(context.Background(), &collectingSender{}); err != nil {
			t.Fatalf("OnConnect: %v", err)
		}
		if strings.Contains(sink.String(), failed) {
			t.Fatalf("log output reports a failed sync after a good one:\n%s", sink.String())
		}
	})
}

// A lone lead byte (no earlier ASCII to walk past) still counts as an
// incomplete character, so the loop must reach i == len(b).
func TestIncompleteUTF8SuffixWholeInputIsTheCharacter(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		in   []byte
		want int
	}{
		{"lone 2-byte lead", []byte{0xc3}, 1},
		{"lone 3-byte lead", []byte{0xe2}, 1},
		{"whole 3-byte prefix", []byte{0xe2, 0x82}, 2},
		{"whole 4-byte prefix", []byte{0xf0, 0x9f, 0x98}, 3},
	}
	for _, tc := range cases {
		if got := incompleteUTF8Suffix(tc.in); got != tc.want {
			t.Errorf("%s: incompleteUTF8Suffix(%x) = %d, want %d", tc.name, tc.in, got, tc.want)
		}
	}
}
