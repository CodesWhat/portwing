// SPDX-License-Identifier: MIT

package docker

import (
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// lockIdentities returns the identities the chain for key locks, as
// acquireStack folds them.
func lockIdentities(cm *ComposeManager, key string) []string {
	chain := cm.stackLockChain(key)
	for i, k := range chain {
		chain[i] = foldStackKey(k)
	}
	return chain
}

// lockKeyOf validates the request and returns the lock identity of the stack.
func lockKeyOf(t *testing.T, cm *ComposeManager, stackDir string) string {
	t.Helper()
	key, err := cm.validateRequest(chainReq(stackDir))
	if err != nil {
		t.Fatalf("validateRequest(%q): %v", stackDir, err)
	}
	chain := lockIdentities(cm, key)
	return chain[len(chain)-1]
}

// Lock identity is a pure function of the requested path, so every spelling a
// case- or normalization-insensitive volume could alias takes one lock. These
// run on any volume: nothing here asks the filesystem which spelling is stored.
func TestAliasedSpellingsShareOneLock(t *testing.T) {
	cm := lockChainManager(t)
	base, err := canonicalStackLockPath(cm.stacksDir)
	if err != nil {
		t.Fatal(err)
	}
	nfc, nfd := "Café", "Café"
	for _, tc := range []struct{ a, b string }{
		{"p/c", "P/C"},
		{"p/c", "p/C"},
		{"p/c/g", "P/c/G"},
		{"team/APP", "team/app"},
		{"team/" + nfc, "team/" + nfd},
		{"team/" + nfc, "TEAM/" + strings.ToUpper(nfd)},
		// Greek final sigma: a simple lowercase would keep these two apart.
		{"team/Σ", "team/ς"},
	} {
		ka := lockIdentities(cm, filepath.Join(base, tc.a))
		kb := lockIdentities(cm, filepath.Join(base, tc.b))
		if !slices.Equal(ka, kb) {
			t.Errorf("%q and %q take different locks:\n %q\n %q", tc.a, tc.b, ka, kb)
		}
	}
	// Different names are still different locks.
	if slices.Equal(lockIdentities(cm, filepath.Join(base, "p/c")), lockIdentities(cm, filepath.Join(base, "p/d"))) {
		t.Error("p/c and p/d share a lock")
	}
}

// A symlink's target keeps the spelling it was made with in the resolved key; it
// folds like every other component.
func TestSymlinkTargetSpellingFoldsIntoTheLockKey(t *testing.T) {
	cm := lockChainManager(t)
	if err := os.MkdirAll(filepath.Join(cm.stacksDir, "Target"), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("Target", filepath.Join(cm.stacksDir, "ln")); err != nil {
		t.Skipf("no symlinks: %v", err)
	}
	// "ln/sub" resolves to .../Target/sub; "target/sub" is spelled otherwise (and
	// on a case-sensitive volume does not exist yet).
	if a, b := lockKeyOf(t, cm, "ln/sub"), lockKeyOf(t, cm, "target/sub"); a != b {
		t.Errorf("ln/sub and target/sub take different locks:\n %q\n %q", a, b)
	}
}

// The lock path reads no directory: the key comes from the requested path and
// the symlinks above it, never from listing what a parent stores.
func TestLockKeyingReadsNoDirectories(t *testing.T) {
	// Recovery scans legitimately read the transaction state directory, so the
	// check is per function: nothing on the lock-keying and journal-matching
	// path may list a directory, whatever helper it goes through in these files.
	roots := []string{
		"foldStackKey", "acquireStack", "lockStackChain", "stackLockChain",
		"rootedStackLockPath", "unresolvedFor", "checkTxnPending",
	}
	readers := map[string]bool{"ReadDir": true, "Readdirnames": true, "Readdir": true}

	fset := token.NewFileSet()
	funcs := map[string]*ast.FuncDecl{}
	for _, file := range []string{"compose.go", "compose_txn.go"} {
		f, err := parser.ParseFile(fset, file, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		for _, d := range f.Decls {
			if fd, ok := d.(*ast.FuncDecl); ok && fd.Body != nil {
				funcs[fd.Name.Name] = fd
			}
		}
	}
	seen := map[string]bool{}
	queue := slices.Clone(roots)
	for len(queue) > 0 {
		name := queue[0]
		queue = queue[1:]
		if seen[name] {
			continue
		}
		seen[name] = true
		fd, ok := funcs[name]
		if !ok {
			continue
		}
		ast.Inspect(fd.Body, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			switch fn := call.Fun.(type) {
			case *ast.SelectorExpr:
				if readers[fn.Sel.Name] {
					t.Errorf("%s reads a directory (%s); the lock key must stay a pure function of the path", name, fn.Sel.Name)
				}
				queue = append(queue, fn.Sel.Name)
			case *ast.Ident:
				queue = append(queue, fn.Name)
			}
			return true
		})
	}
	for _, r := range roots {
		if _, ok := funcs[r]; !ok {
			t.Errorf("%s not found in compose.go or compose_txn.go; update the root list", r)
		}
	}
}

type executed struct {
	resp *ComposeResponse
	err  error
}

func executeAsync(t *testing.T, cm *ComposeManager, stackDir string) <-chan executed {
	t.Helper()
	done := make(chan executed, 1)
	go func() {
		resp, err := cm.Execute(t.Context(), chainReq(stackDir))
		done <- executed{resp, err}
	}()
	return done
}

func requireWaiting(t *testing.T, done <-chan executed, what string) {
	t.Helper()
	select {
	case <-done:
		t.Fatalf("%s did not wait for the lock", what)
	case <-time.After(200 * time.Millisecond):
	}
}

func requireFinished(t *testing.T, done <-chan executed, what string) executed {
	t.Helper()
	select {
	case r := <-done:
		if r.err != nil {
			t.Fatalf("%s: %v", what, r.err)
		}
		return r
	case <-time.After(10 * time.Second):
		t.Fatalf("%s never finished", what)
	}
	return executed{}
}

// The first creation of a stack is the race the old spelling refusal could not
// see: neither directory exists, so neither request has anything to compare.
// Both spellings take one lock, so the second waits for the first instead of
// both making and running in one directory.
func TestFirstCreationUnderTwoSpellingsSerializes(t *testing.T) {
	cm := lockChainManager(t)
	held, err := cm.validateRequest(chainReq("Team/Fresh"))
	if err != nil {
		t.Fatal(err)
	}
	unlock, err := cm.lockStackChain(t.Context(), held)
	if err != nil {
		t.Fatal(err)
	}
	released := false
	defer func() {
		if !released {
			unlock()
		}
	}()

	done := executeAsync(t, cm, "team/fresh")
	requireWaiting(t, done, "team/fresh")
	unlock()
	released = true
	requireFinished(t, done, "team/fresh")

	// Everything it took was released.
	again, err := cm.lockStackChain(t.Context(), held)
	if err != nil {
		t.Fatal(err)
	}
	again()
}

// Where the volume tells "app" and "APP" apart they are two directories that
// now share a lock: the over-serialization costs parallelism only, and both
// requests still complete.
func TestCaseDistinctDirectoriesSerializeButBothSucceed(t *testing.T) {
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
		t.Fatalf("app and APP are different directories but share the physical key %q", k1)
	}

	unlock, err := cm.lockStackChain(t.Context(), k1)
	if err != nil {
		t.Fatal(err)
	}
	released := false
	defer func() {
		if !released {
			unlock()
		}
	}()
	done := executeAsync(t, cm, "APP")
	requireWaiting(t, done, "APP")
	unlock()
	released = true
	if r := requireFinished(t, done, "APP"); !r.resp.Success {
		t.Fatalf("APP = %+v, want success", r.resp)
	}
	resp, err := cm.Execute(t.Context(), chainReq("app"))
	if err != nil || !resp.Success {
		t.Fatalf("app = %+v, %v, want success", resp, err)
	}
}

// A journal left unresolved for one spelling holds back every spelling that
// folds equal, including one an earlier build wrote with the spelling stored
// as-is (the journal's Own is never rewritten).
func TestPendingJournalIsFoundAcrossSpellings(t *testing.T) {
	cm := lockChainManager(t)
	base, err := canonicalStackLockPath(cm.stacksDir)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ name, pendingOwn, request string }{
		{"journal upper request lower", "TEAM/APP", "team/app"},
		{"journal lower request upper", "team/app", "TEAM/App"},
		{"old unfolded journal", "Team/APP", "team/app"},
		{"nfd journal nfc request", "team/Café", "team/Café"},
		{"parent journal child request", "TEAM", "team/app"},
		{"child journal parent request", "Team/APP", "TEAM"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cm := &ComposeManager{stacksDir: cm.stacksDir}
			cm.markTxnPending(tc.pendingOwn, filepath.Join(t.TempDir(), "op"))
			if err := cm.checkTxnPending(filepath.Join(base, tc.request)); !errors.Is(err, errTxnUnresolved) {
				t.Fatalf("checkTxnPending(%q) with a journal for %q = %v, want errTxnUnresolved", tc.request, tc.pendingOwn, err)
			}
		})
	}

	t.Run("another stack is not held back", func(t *testing.T) {
		cm := &ComposeManager{stacksDir: cm.stacksDir}
		cm.markTxnPending("TEAM/APP", filepath.Join(t.TempDir(), "op"))
		if err := cm.checkTxnPending(filepath.Join(base, "team/other")); err != nil {
			t.Fatalf("checkTxnPending(team/other) = %v, want nil", err)
		}
	})
}
