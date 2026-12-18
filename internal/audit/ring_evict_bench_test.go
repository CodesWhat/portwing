// SPDX-License-Identifier: MIT

package audit

import (
	"fmt"
	"testing"
	"time"
)

// BenchmarkRingPreAuthEviction measures one pre-auth push against a full ring
// that is already at its pre-auth budget, so every push evicts the oldest
// pre-auth record. The cost must not scale with the ring size.
func BenchmarkRingPreAuthEviction(b *testing.B) {
	for _, capacity := range []int{256, 65536} {
		b.Run(fmt.Sprintf("size=%d", capacity), func(b *testing.B) {
			rb := newRing(capacity)
			for i := 0; i < capacity; i++ {
				rb.push(privilegedRecord(preAuthTestEpoch, i))
			}
			// Distinct sources, spaced past the coalescing window, so the
			// coalescing walk stops at the newest record and only eviction is
			// timed. The budget is filled first so every timed push evicts.
			recs := make([]Record, b.N+preAuthBudget(capacity))
			for i := range recs {
				recs[i] = preAuthDenial(preAuthTestEpoch.Add(time.Duration(i+1)*(preAuthCoalesceWindow+time.Second)), fmt.Sprintf("src-%d", i), "/x")
			}
			warm := preAuthBudget(capacity)
			for i := 0; i < warm; i++ {
				rb.push(recs[i])
			}
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				rb.push(recs[warm+i])
			}
		})
	}
}
