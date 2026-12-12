// SPDX-License-Identifier: MIT

package docker

import (
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"testing"
	"time"
)

// lockChainManager is a manager over a parent stack "p", its child "p/c" and
// its grandchild "p/c/g", each with a compose file, and a compose binary that
// succeeds at once.
func lockChainManager(t *testing.T) *ComposeManager {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("shell script")
	}
	dir := t.TempDir()
	for _, s := range []string{"p", "p/c", "p/c/g", "other"} {
		mkStack(t, filepath.Join(dir, s))
	}
	bin := filepath.Join(dir, "fake-compose")
	if err := os.WriteFile(bin, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	return &ComposeManager{stacksDir: dir, composeBin: bin, isV2: false}
}

func chainReq(stackDir string) ComposeRequest {
	return ComposeRequest{Operation: "up", StackName: "s", StackDir: stackDir}
}

// startExecute runs Execute in the background and returns a channel that
// reports whether it succeeded.
func startExecute(t *testing.T, cm *ComposeManager, stackDir string) <-chan bool {
	t.Helper()
	done := make(chan bool, 1)
	go func() {
		resp, err := cm.Execute(t.Context(), chainReq(stackDir))
		done <- err == nil && resp.Success
	}()
	return done
}

func assertBlocked(t *testing.T, done <-chan bool, what string) {
	t.Helper()
	select {
	case <-done:
		t.Fatalf("%s did not wait for the lock", what)
	case <-time.After(200 * time.Millisecond):
	}
}

func assertCompletes(t *testing.T, done <-chan bool, what string) {
	t.Helper()
	select {
	case ok := <-done:
		if !ok {
			t.Fatalf("%s failed", what)
		}
	case <-time.After(10 * time.Second):
		t.Fatalf("%s never finished", what)
	}
}

func TestParentAndChildStacksShareLocks(t *testing.T) {
	cm := lockChainManager(t)
	key := func(dir string) string {
		k, err := cm.validateRequest(chainReq(dir))
		if err != nil {
			t.Fatal(err)
		}
		return k
	}

	t.Run("a child request waits for a parent request", func(t *testing.T) {
		unlock, err := cm.lockStackChain(t.Context(), key("p"))
		if err != nil {
			t.Fatal(err)
		}
		done := startExecute(t, cm, "p/c")
		assertBlocked(t, done, "the child's request")
		unlock()
		assertCompletes(t, done, "the child's request")
	})

	t.Run("a parent request waits for a child request", func(t *testing.T) {
		unlock, err := cm.lockStackChain(t.Context(), key("p/c/g"))
		if err != nil {
			t.Fatal(err)
		}
		done := startExecute(t, cm, "p")
		assertBlocked(t, done, "the parent's request")
		unlock()
		assertCompletes(t, done, "the parent's request")
	})

	t.Run("unrelated stacks do not wait", func(t *testing.T) {
		unlock, err := cm.lockStackChain(t.Context(), key("p/c"))
		if err != nil {
			t.Fatal(err)
		}
		defer unlock()
		assertCompletes(t, startExecute(t, cm, "other"), "an unrelated stack's request")
	})

	t.Run("a canceled wait releases the locks already taken", func(t *testing.T) {
		held, err := cm.lockStackChain(t.Context(), key("p/c"))
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := contextWithTimeout(t, 100*time.Millisecond)
		defer cancel()
		// The grandchild's chain takes p and p/c root-first, then blocks on p/c/g
		// only if it is held. Here p/c is held, so the chain stops after p.
		if unlock, err := cm.lockStackChain(ctx, key("p/c/g")); err == nil {
			unlock()
			t.Fatal("took the chain while the child was held")
		}
		held()
		unlock, err := cm.lockStackChain(t.Context(), key("p/c/g"))
		if err != nil {
			t.Fatalf("locks leaked after a canceled wait: %v", err)
		}
		unlock()
	})

	t.Run("mixed parent and child load never deadlocks", func(t *testing.T) {
		var wg sync.WaitGroup
		results := make(chan bool, 60)
		for i := range 60 {
			dir := []string{"p", "p/c", "p/c/g", "other"}[i%4]
			wg.Add(1)
			go func() {
				defer wg.Done()
				resp, err := cm.Execute(t.Context(), chainReq(dir))
				results <- err == nil && resp.Success
			}()
		}
		finished := make(chan struct{})
		go func() { wg.Wait(); close(finished) }()
		select {
		case <-finished:
		case <-time.After(30 * time.Second):
			t.Fatal("concurrent parent and child requests deadlocked")
		}
		close(results)
		for ok := range results {
			if !ok {
				t.Fatal("a request failed")
			}
		}
	})
}
