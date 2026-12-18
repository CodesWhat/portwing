// SPDX-License-Identifier: MIT

package docker

import (
	"fmt"
	"testing"
)

// BenchmarkEventDedupe measures the per-event cost of the since-backfill
// dedupe: building the key and consulting the bounded seen-set, once the set is
// full and every new key evicts the oldest.
func BenchmarkEventDedupe(b *testing.B) {
	es := &EventStream{}
	ev := DockerEvent{Type: "container", Action: "die", Actor: Actor{ID: fmt.Sprintf("%064x", 7)}}
	for i := 0; i < seenEventKeys+16; i++ {
		ev.TimeNano = 1765320000000000000 + int64(i)
		es.rememberKey(ev.DedupeKey())
	}
	b.ReportAllocs()
	n := int64(seenEventKeys + 16)
	for b.Loop() {
		ev.TimeNano = 1765320000000000000 + n
		_ = es.rememberKey(ev.DedupeKey())
		n++
	}
}
