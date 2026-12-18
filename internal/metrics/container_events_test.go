// SPDX-License-Identifier: MIT

package metrics_test

import (
	"fmt"
	"strings"
	"testing"

	"github.com/codeswhat/portwing/internal/metrics"
)

func containerEventCount(t *testing.T, event string) uint64 {
	t.Helper()
	var b strings.Builder
	metrics.NewRegistry().WritePrometheus(&b, metrics.EscapeLabelValue)
	prefix := fmt.Sprintf("portwing_container_events_total{event=%q} ", event)
	for _, line := range strings.Split(b.String(), "\n") {
		if rest, ok := strings.CutPrefix(line, prefix); ok {
			var n uint64
			if _, err := fmt.Sscan(rest, &n); err != nil {
				t.Fatalf("parse %q: %v", line, err)
			}
			return n
		}
	}
	t.Fatalf("no %s series", event)
	return 0
}

// Not parallel: the counters are process-wide.
func TestRecordContainerEvent(t *testing.T) {
	events := []string{"die", "oom", "restart", "kill", "health_status"}
	before := map[string]uint64{}
	for _, e := range events {
		before[e] = containerEventCount(t, e)
	}
	for _, action := range []string{"die", "die", "oom", "restart", "kill", "health_status: healthy", "start", "destroy", ""} {
		metrics.RecordContainerEvent(action)
	}
	want := map[string]uint64{"die": 2, "oom": 1, "restart": 1, "kill": 1, "health_status": 1}
	for _, e := range events {
		if got := containerEventCount(t, e) - before[e]; got != want[e] {
			t.Errorf("%s moved by %d, want %d", e, got, want[e])
		}
	}
}
