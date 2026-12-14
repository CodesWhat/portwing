// SPDX-License-Identifier: MIT

package docker

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// queuedOn reports how many requests wait in the queue of one lock key.
func queuedOn(cm *ComposeManager, lockKey string) int {
	cm.stackLocksMu.Lock()
	defer cm.stackLocksMu.Unlock()
	if e := cm.stackLocks[foldStackKey(lockKey)]; e != nil {
		return len(e.queue)
	}
	return 0
}

// waitQueued blocks until n requests wait on lockKey, so tests control arrival
// order instead of sleeping.
func waitQueued(t *testing.T, cm *ComposeManager, lockKey string, n int) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for queuedOn(cm, lockKey) != n {
		if time.Now().After(deadline) {
			t.Fatalf("queue on %s = %d, want %d", lockKey, queuedOn(cm, lockKey), n)
		}
		time.Sleep(time.Millisecond)
	}
}

// A child queued behind a waiting parent is served before a parent that
// arrived after it.
func TestStackLocksGrantInArrivalOrder(t *testing.T) {
	cm, key := lockSharedManager(t)
	parentKey := key("p")

	running, err := cm.lockStackChain(t.Context(), key("p/c"))
	if err != nil {
		t.Fatal(err)
	}
	firstParent := attempt(cm, t.Context(), parentKey)
	waitQueued(t, cm, parentKey, 1)
	child := attempt(cm, t.Context(), key("p/d"))
	waitQueued(t, cm, parentKey, 2)
	laterParent := attempt(cm, t.Context(), parentKey)
	waitQueued(t, cm, parentKey, 3)

	running()
	unlockFirst := mustAcquireSoon(t, firstParent, "the first parent")
	mustStayBlocked(t, child, "the child behind the first parent")
	unlockFirst()
	unlockChild := mustAcquireSoon(t, child, "the child, queued before the later parent")
	mustStayBlocked(t, laterParent, "the later parent behind the child")
	unlockChild()
	mustAcquireSoon(t, laterParent, "the later parent")()
	if n := lockEntries(cm); n != 0 {
		t.Fatalf("retained lock entries=%d", n)
	}
}

// Consecutive shared requests are granted together, and a shared request that
// arrives behind a waiting exclusive one does not jump it.
func TestStackLocksGrantConsecutiveSharedRequestsTogether(t *testing.T) {
	cm, key := lockSharedManager(t)
	parentKey := key("p")

	holder, err := cm.lockStackChain(t.Context(), parentKey)
	if err != nil {
		t.Fatal(err)
	}
	a := attempt(cm, t.Context(), key("p/c"))
	waitQueued(t, cm, parentKey, 1)
	b := attempt(cm, t.Context(), key("p/d"))
	waitQueued(t, cm, parentKey, 2)
	parent := attempt(cm, t.Context(), parentKey)
	waitQueued(t, cm, parentKey, 3)
	late := attempt(cm, t.Context(), key("p/c/g"))
	waitQueued(t, cm, parentKey, 4)

	holder()
	unlockA := mustAcquireSoon(t, a, "the first child")
	unlockB := mustAcquireSoon(t, b, "the second child, granted with the first")
	mustStayBlocked(t, parent, "the parent behind both children")
	mustStayBlocked(t, late, "a later child, which must not jump the waiting parent")
	unlockA()
	mustStayBlocked(t, parent, "the parent while one child still runs")
	unlockB()
	unlockParent := mustAcquireSoon(t, parent, "the parent")
	mustStayBlocked(t, late, "the later child behind the parent")
	unlockParent()
	mustAcquireSoon(t, late, "the later child")()
	if n := lockEntries(cm); n != 0 {
		t.Fatalf("retained lock entries=%d", n)
	}
}

// A waiter that gives up is dropped from wherever it sits in the queue, and
// the requests left are still granted in order and together.
func TestStackLocksCancelledWaiterLeavesTheQueue(t *testing.T) {
	cm := &ComposeManager{}
	const k = "/stacks/k"
	holder, err := cm.lockStack(t.Context(), k)
	if err != nil {
		t.Fatal(err)
	}
	type result struct {
		unlock func()
		err    error
	}
	acquire := func(ctx context.Context, shared bool) <-chan result {
		out := make(chan result, 1)
		go func() {
			u, err := cm.acquireStack(ctx, k, shared)
			out <- result{u, err}
		}()
		return out
	}
	first := acquire(t.Context(), true)
	waitQueued(t, cm, k, 1)
	ctx, cancel := context.WithCancel(t.Context())
	middle := acquire(ctx, false)
	waitQueued(t, cm, k, 2)
	last := acquire(t.Context(), true)
	waitQueued(t, cm, k, 3)

	cancel()
	if r := <-middle; r.err == nil {
		r.unlock()
		t.Fatal("the cancelled waiter took the lock")
	}
	waitQueued(t, cm, k, 2)

	holder()
	var unlocks []func()
	for _, ch := range []<-chan result{first, last} {
		select {
		case r := <-ch:
			if r.err != nil {
				t.Fatal(r.err)
			}
			unlocks = append(unlocks, r.unlock)
		case <-time.After(5 * time.Second):
			t.Fatal("a shared waiter was not woken once the cancelled one left")
		}
	}
	for _, u := range unlocks {
		u()
	}
	if n := lockEntries(cm); n != 0 {
		t.Fatalf("retained lock entries=%d", n)
	}
}

// A steady stream of parent requests doesn't hold a child back for good: the
// child is served after the parents queued ahead of it.
func TestStackLocksParentStreamDoesNotStarveAChild(t *testing.T) {
	cm, key := lockSharedManager(t)
	parentKey, childKey := key("p"), key("p/c")

	var stop atomic.Bool
	var wg sync.WaitGroup
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for !stop.Load() {
				unlock, err := cm.lockStackChain(t.Context(), parentKey)
				if err != nil {
					return
				}
				time.Sleep(time.Millisecond)
				unlock()
			}
		}()
	}
	t.Cleanup(func() { stop.Store(true); wg.Wait() })

	// Let the stream settle into a held lock plus queued parents.
	deadline := time.Now().Add(5 * time.Second)
	for queuedOn(cm, parentKey) < 2 {
		if time.Now().After(deadline) {
			t.Fatal("the parent stream never queued")
		}
		time.Sleep(time.Millisecond)
	}

	start := time.Now()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	unlock, err := cm.lockStackChain(ctx, childKey)
	if err != nil {
		t.Fatalf("the child starved behind the parent stream: %v", err)
	}
	unlock()
	if took := time.Since(start); took > 2*time.Second {
		t.Fatalf("the child waited %v behind four parents", took)
	}
	stop.Store(true)
	wg.Wait()
	if n := lockEntries(cm); n != 0 {
		t.Fatalf("retained lock entries=%d", n)
	}
}
