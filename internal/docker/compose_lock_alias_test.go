// SPDX-License-Identifier: MIT

package docker

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// COMPOSE-GUARD-FOLLOWUP: on a case-insensitive stacks volume "p/c" and "P/C"
// are one directory. Their lock keys have to be one key, or two requests for
// the same stack run at once and one can replace the compose file between the
// other's validation and its run. Landlock doesn't touch this: it is a lock
// identity, not a file access.
func TestCaseAliasesOfAStackShareOneLock(t *testing.T) {
	cm := lockChainManager(t)
	if _, err := os.Stat(filepath.Join(cm.stacksDir, "P", "C")); err != nil {
		t.Skip("the stacks volume is case-sensitive, so a case alias of a stack can't exist here")
	}
	key := func(dir string) string {
		t.Helper()
		k, err := cm.validateRequest(chainReq(dir))
		if err != nil {
			t.Fatalf("validateRequest(%q): %v", dir, err)
		}
		return k
	}

	want := key("p/c")
	for _, alias := range []string{"P/C", "p/C", "P/c", "P/./C"} {
		if got := key(alias); got != want {
			t.Errorf("lock key for %q = %q, want the one for p/c (%q)", alias, got, want)
		}
	}
	// A parent spelled another way keys the stack's whole chain the same.
	if got, want := cm.stackLockChain(key("P/C/G")), cm.stackLockChain(key("p/c/g")); strings.Join(got, "|") != strings.Join(want, "|") {
		t.Errorf("lock chain for P/C/G = %v, want %v", got, want)
	}

	// The same stack through its alias waits for the request that holds it.
	unlock, err := cm.lockStackChain(t.Context(), key("p/c"))
	if err != nil {
		t.Fatal(err)
	}
	done := startExecute(t, cm, "P/C")
	assertBlocked(t, done, "the case alias's request")
	unlock()
	assertCompletes(t, done, "the case alias's request")
}

// Where the volume tells "app" and "APP" apart they are two stacks, and keep two
// locks: the alias handling must not merge directories that differ.
func TestDirectoriesDifferingOnlyByCaseKeepSeparateLocks(t *testing.T) {
	cm := lockChainManager(t)
	for _, name := range []string{"app", "APP"} {
		dir := filepath.Join(cm.stacksDir, name)
		if err := os.Mkdir(dir, 0o755); err != nil {
			t.Skipf("the stacks volume is case-insensitive, so %s can't be a second directory: %v", name, err)
		}
		mkStack(t, dir)
	}
	k1, err := cm.validateRequest(chainReq("app"))
	if err != nil {
		t.Fatal(err)
	}
	k2, err := cm.validateRequest(chainReq("APP"))
	if err != nil {
		t.Fatal(err)
	}
	if k1 == k2 {
		t.Fatalf("app and APP are different directories but share the lock key %q", k1)
	}
	unlock, err := cm.lockStackChain(t.Context(), k1)
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	ctx, cancel := contextWithTimeout(t, 2*time.Second)
	defer cancel()
	other, err := cm.lockStackChain(ctx, k2)
	if err != nil {
		t.Fatalf("APP waited for app: %v", err)
	}
	other()
}
