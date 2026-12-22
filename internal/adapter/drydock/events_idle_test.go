// SPDX-License-Identifier: MIT

package drydock

import (
	"testing"
	"time"
)

// waitEventsIdle blocks until every event handed to the adapter has been
// recorded, so a test can read the ring after a die event's inspect.
func waitEventsIdle(t *testing.T, a *Adapter) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !a.eventsIdle() {
		if time.Now().After(deadline) {
			t.Fatal("the adapter still has events in flight after 10s")
		}
		time.Sleep(5 * time.Millisecond)
	}
}
