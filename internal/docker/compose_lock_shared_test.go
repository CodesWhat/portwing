// SPDX-License-Identifier: MIT

package docker

import (
	"context"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

// lockSharedManager is lockChainManager plus a second child "p/d" and a
// grandchild "p/d/g", so there are sibling stacks under one parent.
func lockSharedManager(t *testing.T) (*ComposeManager, func(string) string) {
	t.Helper()
	cm := lockChainManager(t)
	for _, s := range []string{"p/d", "p/d/g"} {
		mkStack(t, filepath.Join(cm.stacksDir, s))
	}
	key := func(dir string) string {
		k, err := cm.validateRequest(chainReq(dir))
		if err != nil {
			t.Fatal(err)
		}
		return k
	}
	return cm, key
}

// attempt takes a stack's lock chain in the background and reports when it has
// it.
func attempt(cm *ComposeManager, ctx context.Context, key string) <-chan func() {
	got := make(chan func(), 1)
	go func() {
		unlock, err := cm.lockStackChain(ctx, key)
		if err != nil {
			close(got)
			return
		}
		got <- unlock
	}()
	return got
}

func mustAcquireSoon(t *testing.T, got <-chan func(), what string) func() {
	t.Helper()
	select {
	case unlock, ok := <-got:
		if !ok {
			t.Fatalf("%s failed", what)
		}
		return unlock
	case <-time.After(5 * time.Second):
		t.Fatalf("%s never got the lock", what)
		return nil
	}
}

func mustStayBlocked(t *testing.T, got <-chan func(), what string) {
	t.Helper()
	select {
	case unlock, ok := <-got:
		if ok {
			unlock()
		}
		t.Fatalf("%s did not wait for the lock", what)
	case <-time.After(200 * time.Millisecond):
	}
}

func lockEntries(cm *ComposeManager) int {
	cm.stackLocksMu.Lock()
	defer cm.stackLocksMu.Unlock()
	return len(cm.stackLocks)
}

func TestSiblingStacksUnderOneParentLockConcurrently(t *testing.T) {
	cm, key := lockSharedManager(t)

	first, err := cm.lockStackChain(t.Context(), key("p/c"))
	if err != nil {
		t.Fatal(err)
	}
	// p/d shares only the parent with p/c, and both hold it shared.
	second := mustAcquireSoon(t, attempt(cm, t.Context(), key("p/d")), "the sibling")
	// A sibling's own child is excluded by that sibling, and a second request
	// for the same stack by the first. Both give up once they've been seen to
	// wait.
	waitCtx, stopWaiting := context.WithCancel(t.Context())
	mustStayBlocked(t, attempt(cm, waitCtx, key("p/d/g")), "the sibling's child")
	mustStayBlocked(t, attempt(cm, waitCtx, key("p/c")), "a second request for the same stack")
	stopWaiting()

	second()
	first()
	deadline := time.Now().Add(5 * time.Second)
	for lockEntries(cm) != 0 {
		if time.Now().After(deadline) {
			t.Fatalf("retained lock entries=%d", lockEntries(cm))
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestParentAndChildLocksExcludeEachOther(t *testing.T) {
	cm, key := lockSharedManager(t)

	t.Run("a parent blocks a child", func(t *testing.T) {
		parent, err := cm.lockStackChain(t.Context(), key("p"))
		if err != nil {
			t.Fatal(err)
		}
		child := attempt(cm, t.Context(), key("p/c"))
		mustStayBlocked(t, child, "the child")
		parent()
		mustAcquireSoon(t, child, "the child after the parent finished")()
	})

	t.Run("a child blocks a parent", func(t *testing.T) {
		child, err := cm.lockStackChain(t.Context(), key("p/c"))
		if err != nil {
			t.Fatal(err)
		}
		parent := attempt(cm, t.Context(), key("p"))
		mustStayBlocked(t, parent, "the parent")
		child()
		mustAcquireSoon(t, parent, "the parent after the child finished")()
	})

	t.Run("a grandchild blocks a parent", func(t *testing.T) {
		grandchild, err := cm.lockStackChain(t.Context(), key("p/c/g"))
		if err != nil {
			t.Fatal(err)
		}
		parent := attempt(cm, t.Context(), key("p"))
		mustStayBlocked(t, parent, "the parent")
		grandchild()
		mustAcquireSoon(t, parent, "the parent after the grandchild finished")()
	})
}

// A waiting parent holds back new children, and gives the way back when it is
// canceled.
func TestWaitingParentHoldsBackNewChildrenUntilCanceled(t *testing.T) {
	cm, key := lockSharedManager(t)

	running, err := cm.lockStackChain(t.Context(), key("p/c"))
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	waitingParent := attempt(cm, ctx, key("p"))
	mustStayBlocked(t, waitingParent, "the parent")

	sibling := attempt(cm, t.Context(), key("p/d"))
	mustStayBlocked(t, sibling, "a new sibling behind the waiting parent")

	cancel()
	if unlock, ok := <-waitingParent; ok {
		unlock()
		t.Fatal("the canceled parent took the lock")
	}
	mustAcquireSoon(t, sibling, "the sibling once the parent gave up")()
	running()
	if n := lockEntries(cm); n != 0 {
		t.Fatalf("retained lock entries=%d", n)
	}
}

// TestParentChildAndSiblingLoadNeverDeadlocks drives chains of every shape at
// once, checking the exclusion rules while they hold. Run it with -race.
func TestParentChildAndSiblingLoadNeverDeadlocks(t *testing.T) {
	cm, key := lockSharedManager(t)
	dirs := []string{"p", "p/c", "p/d", "p/c/g", "p/d/g", "other"}

	var mu sync.Mutex
	exclusive := map[string]int{}
	shared := map[string]int{}
	check := func(cond bool, msg string) {
		if !cond {
			t.Error(msg)
		}
	}
	enter := func(chain []string) {
		mu.Lock()
		defer mu.Unlock()
		target := chain[len(chain)-1]
		check(exclusive[target] == 0 && shared[target] == 0, "an exclusive hold overlaps another hold on "+target)
		for _, a := range chain[:len(chain)-1] {
			check(exclusive[a] == 0, "a shared hold overlaps an exclusive one on "+a)
			shared[a]++
		}
		exclusive[target]++
	}
	leave := func(chain []string) {
		mu.Lock()
		defer mu.Unlock()
		exclusive[chain[len(chain)-1]]--
		for _, a := range chain[:len(chain)-1] {
			shared[a]--
		}
	}

	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	var wg sync.WaitGroup
	for i := range 240 {
		dir := key(dirs[i%len(dirs)])
		wg.Add(1)
		go func() {
			defer wg.Done()
			unlock, err := cm.lockStackChain(ctx, dir)
			if err != nil {
				t.Errorf("lock %s: %v", dir, err)
				return
			}
			chain := cm.stackLockChain(dir)
			enter(chain)
			time.Sleep(time.Millisecond)
			leave(chain)
			unlock()
		}()
	}
	finished := make(chan struct{})
	go func() { wg.Wait(); close(finished) }()
	select {
	case <-finished:
	case <-time.After(30 * time.Second):
		t.Fatal("concurrent parent, child and sibling locks deadlocked")
	}
	if n := lockEntries(cm); n != 0 {
		t.Fatalf("retained lock entries=%d", n)
	}
}
