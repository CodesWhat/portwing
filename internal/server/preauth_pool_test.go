// SPDX-License-Identifier: MIT

package server

import (
	"context"
	"fmt"
	"testing"
)

func BenchmarkAcquirePreAuth(b *testing.B) {
	rl := NewRateLimiter()
	defer rl.Stop()
	ctx := context.Background()
	b.ReportAllocs()
	for b.Loop() {
		rel, err := rl.acquirePreAuth(ctx, "198.51.100.5")
		if err != nil {
			b.Fatal(err)
		}
		rel()
	}
}

func TestAcquirePreAuthIdleSourceAllocations(t *testing.T) {
	rl := NewRateLimiter()
	defer rl.Stop()
	ctx := context.Background()
	acquire := func() {
		rel, err := rl.acquirePreAuth(ctx, "198.51.100.5")
		if err != nil {
			t.Fatal(err)
		}
		rel()
	}
	acquire() // warm the free lists
	// The hold and its release func; the map entry and channel are reused.
	if allocs := testing.AllocsPerRun(200, acquire); allocs > 2 {
		t.Errorf("idle-source acquire/release allocates %v times, want at most 2", allocs)
	}
}

func TestAcquirePreAuthDoubleReleaseIsIgnored(t *testing.T) {
	rl := NewRateLimiter()
	defer rl.Stop()
	rel, err := rl.acquirePreAuth(context.Background(), "198.51.100.5")
	if err != nil {
		t.Fatal(err)
	}
	rel()
	// Another holder takes the slot; the stale second release must not free it.
	other, err := rl.acquirePreAuth(context.Background(), "198.51.100.5")
	if err != nil {
		t.Fatal(err)
	}
	rel()
	if refs := preAuthRefs(rl, "198.51.100.5"); refs != 1 {
		t.Errorf("stale release changed refs to %d, want 1", refs)
	}
	other()
	if n := preAuthTableLen(rl); n != 0 {
		t.Errorf("table holds %d entries after release", n)
	}
	// The slot count is intact: all defaultMaxPreAuth slots are still takeable.
	var rels []func()
	for i := 0; i < defaultMaxPreAuth; i++ {
		r, err := rl.acquirePreAuth(context.Background(), "198.51.100.5")
		if err != nil {
			t.Fatal(err)
		}
		rels = append(rels, r)
	}
	for _, r := range rels {
		r()
	}
}

func TestAcquirePreAuthTablesStayBoundedUnderDistinctSources(t *testing.T) {
	rl := NewRateLimiter()
	defer rl.Stop()
	ctx := context.Background()

	// A flood of sources, none released until the end, holds one entry each.
	const sources = 5 * maxPreAuthFree
	rels := make([]func(), 0, sources)
	for i := 0; i < sources; i++ {
		rel, err := rl.acquirePreAuth(ctx, fmt.Sprintf("10.%d.%d.1", i/256, i%256))
		if err != nil {
			t.Fatal(err)
		}
		rels = append(rels, rel)
	}
	if n := preAuthTableLen(rl); n != sources {
		t.Fatalf("table holds %d entries for %d sources in flight", n, sources)
	}
	for _, rel := range rels {
		rel()
	}
	if n := preAuthTableLen(rl); n != 0 {
		t.Errorf("table holds %d entries after every release, want 0", n)
	}
	rl.preAuthMu.Lock()
	free := len(rl.preAuthFree)
	rl.preAuthMu.Unlock()
	if free > maxPreAuthFree {
		t.Errorf("free list grew to %d sems, cap is %d", free, maxPreAuthFree)
	}

	// Sequential sources reuse the same few objects and leave nothing behind.
	for i := 0; i < 10*maxPreAuthFree; i++ {
		rel, err := rl.acquirePreAuth(ctx, fmt.Sprintf("172.16.%d.%d", i/256, i%256))
		if err != nil {
			t.Fatal(err)
		}
		rel()
	}
	if n := preAuthTableLen(rl); n != 0 {
		t.Errorf("table holds %d entries after sequential sources", n)
	}
}

func TestAcquirePreAuthReusesSemWithChangedLimit(t *testing.T) {
	rl := NewRateLimiter()
	defer rl.Stop()
	ctx := context.Background()
	rel, err := rl.acquirePreAuth(ctx, "198.51.100.5")
	if err != nil {
		t.Fatal(err)
	}
	rel()
	rl.maxPreAuth = 1
	first, err := rl.acquirePreAuth(ctx, "198.51.100.5")
	if err != nil {
		t.Fatal(err)
	}
	cctx, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := rl.acquirePreAuth(cctx, "198.51.100.5"); err == nil {
		t.Error("second slot granted with a limit of 1")
	}
	first()
}
