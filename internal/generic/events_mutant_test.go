// SPDX-License-Identifier: MIT

package generic

// events_mutant_test.go adds tests that target Gremlins mutants in events.go.

import (
	"testing"
	"time"
)

// TestNewEventBroadcasterHeartbeatInterval pins the production keepalive
// interval against the ARITHMETIC_BASE mutant on `30 * time.Second`
// (events.go:81:25). Turned into a division it is a zero interval, which the
// other tests only notice because time.NewTicker panics on it.
func TestNewEventBroadcasterHeartbeatInterval(t *testing.T) {
	t.Parallel()

	if got, want := NewEventBroadcaster().heartbeatInterval, 30*time.Second; got != want {
		t.Fatalf("heartbeatInterval = %v, want %v", got, want)
	}
}
