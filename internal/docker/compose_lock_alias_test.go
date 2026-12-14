// SPDX-License-Identifier: MIT

package docker

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// caseInsensitiveVolume skips the test unless the stacks volume treats "P/C" as
// the directory "p/c".
func caseInsensitiveVolume(t *testing.T, cm *ComposeManager) {
	t.Helper()
	if _, err := os.Stat(filepath.Join(cm.stacksDir, "P", "C")); err != nil {
		t.Skip("the stacks volume is case-sensitive, so a case alias of a stack can't exist here")
	}
}

// COMPOSE-GUARD-FOLLOWUP: on a case-insensitive stacks volume "p/c" and "P/C"
// are one directory, but lock keys, journal owners and file checks keep the
// spelling a request used, so a request under the other spelling would not wait
// for the first. A stack name that differs from its directory's spelling is
// refused, and the one spelling the directory has keeps working.
func TestStackNameDifferingFromItsDirectorySpellingIsRefused(t *testing.T) {
	cm := lockChainManager(t)
	caseInsensitiveVolume(t, cm)

	for _, tc := range []struct{ dir, existing string }{
		{"P/C", "p/c"},
		{"p/C", "p/c"},
		{"P/c", "p/c"},
		{"P/./C", "p/c"},
		{"P/C/G", "p/c/g"},
		{"p/c/G", "p/c/g"},
		{"OTHER", "other"},
		// The directory below does not exist, but its parent is spelled wrong.
		{"P/new", "p/new"},
	} {
		_, err := cm.validateRequest(chainReq(tc.dir))
		if err == nil {
			t.Errorf("validateRequest(%q) accepted a stack spelled differently from %q", tc.dir, tc.existing)
			continue
		}
		var spelling errStackSpelling
		if !errors.As(err, &spelling) {
			t.Errorf("validateRequest(%q) = %v, want the spelling refusal", tc.dir, err)
			continue
		}
		if !strings.Contains(err.Error(), "use \""+tc.existing+"\"") {
			t.Errorf("validateRequest(%q) = %v, want it to name %q", tc.dir, err, tc.existing)
		}
	}

	// The directory's own spelling, and a stack that doesn't exist yet, are fine.
	for _, dir := range []string{"p/c", "p/./c", "p/c/g", "other", "p/NEW", "fresh/Stack"} {
		if _, err := cm.validateRequest(chainReq(dir)); err != nil {
			t.Errorf("validateRequest(%q): %v", dir, err)
		}
	}

	// Execute reports it in the validation shape: no error, success false.
	resp, err := cm.Execute(t.Context(), chainReq("P/C"))
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if resp.Success || !strings.Contains(resp.Error, `use "p/c"`) {
		t.Errorf("Execute(P/C) = %+v, want a refusal that names p/c", resp)
	}
}

// A directory can appear, under another spelling, while a request waits for its
// locks. The request checks again once it holds them, and refuses.
func TestSpellingIsCheckedAgainAfterTheLockWait(t *testing.T) {
	cm := lockChainManager(t)
	caseInsensitiveVolume(t, cm)

	// Neither spelling exists yet, so both validate and key by their own spelling.
	key, err := cm.validateRequest(chainReq("team/APP"))
	if err != nil {
		t.Fatal(err)
	}
	unlock, err := cm.lockStackChain(t.Context(), key)
	if err != nil {
		t.Fatal(err)
	}
	released := false
	defer func() {
		if !released {
			unlock()
		}
	}()

	type result struct {
		resp *ComposeResponse
		err  error
	}
	done := make(chan result, 1)
	go func() {
		resp, err := cm.Execute(t.Context(), chainReq("team/APP"))
		done <- result{resp, err}
	}()
	select {
	case <-done:
		t.Fatal("the request did not wait for the lock")
	case <-time.After(200 * time.Millisecond):
	}

	// Another request creates the stack as team/app while this one waits.
	mkStack(t, filepath.Join(cm.stacksDir, "team", "app"))
	unlock()
	released = true

	select {
	case r := <-done:
		if r.err != nil {
			t.Fatalf("Execute: %v", r.err)
		}
		if r.resp.Success || !strings.Contains(r.resp.Error, `use "team/app"`) {
			t.Fatalf("Execute(team/APP) = %+v, want a refusal that names team/app", r.resp)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the request never finished")
	}
	// The refused request released everything it took.
	again, err := cm.lockStackChain(t.Context(), key)
	if err != nil {
		t.Fatal(err)
	}
	again()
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
