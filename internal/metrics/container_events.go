// SPDX-License-Identifier: MIT

package metrics

import (
	"fmt"
	"strings"
	"sync/atomic"
)

// containerEventNames is the closed label set of portwing_container_events_total.
// Events outside it aren't counted, and there is no per-container label, so
// container churn can't grow the series count.
var containerEventNames = [...]string{"die", "oom", "restart", "kill", "health_status"}

// containerEventCounts holds one counter per containerEventNames entry. It is
// process-wide because the one Docker events consumer feeds every /metrics
// endpoint in the process.
var containerEventCounts [len(containerEventNames)]atomic.Uint64

// RecordContainerEvent counts a Docker container event action when it is one
// of the tracked lifecycle actions. Docker reports health changes as
// "health_status: healthy", so the action is matched up to the colon.
func RecordContainerEvent(action string) {
	if name, _, found := strings.Cut(action, ":"); found {
		action = name
	}
	for i, name := range containerEventNames {
		if name == action {
			containerEventCounts[i].Add(1)
			return
		}
	}
}

// writeContainerEvents appends portwing_container_events_total.
func writeContainerEvents(b *strings.Builder) {
	fmt.Fprintf(b, "# HELP portwing_container_events_total Docker container events seen by the agent since start, by event.\n")
	fmt.Fprintf(b, "# TYPE portwing_container_events_total counter\n")
	for i, name := range containerEventNames {
		fmt.Fprintf(b, "portwing_container_events_total{event=\"%s\"} %d\n", name, containerEventCounts[i].Load())
	}
}
