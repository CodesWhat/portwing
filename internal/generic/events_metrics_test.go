// SPDX-License-Identifier: MIT

package generic

import (
	"strings"
	"testing"

	"github.com/codeswhat/portwing/internal/docker"
	"github.com/codeswhat/portwing/internal/metrics"
)

func dieCount(t *testing.T) string {
	t.Helper()
	var b strings.Builder
	metrics.NewRegistry().WritePrometheus(&b, metrics.EscapeLabelValue)
	for _, line := range strings.Split(b.String(), "\n") {
		if strings.HasPrefix(line, `portwing_container_events_total{event="die"}`) {
			return line
		}
	}
	t.Fatal("no die series")
	return ""
}

// Not parallel: the counters are process-wide.
func TestPumpUpstreamCountsEvents(t *testing.T) {
	before := dieCount(t)
	ch := make(chan docker.DockerEvent, 1)
	ch <- docker.DockerEvent{Action: "die"}
	close(ch)
	NewEventBroadcaster(nil).pumpUpstream(ch)
	if after := dieCount(t); after == before {
		t.Fatalf("die counter did not move: %s", after)
	}
}
