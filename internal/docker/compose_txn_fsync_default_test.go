// SPDX-License-Identifier: MIT

package docker

import (
	"os"
	"path/filepath"
	"testing"
)

// realTxnFsync is the production hook, read before anything can swap it.
var realTxnFsync = txnFsync

// useRealFsync puts the production hook back for one test or benchmark.
func useRealFsync(t testing.TB) {
	t.Helper()
	orig := txnFsync
	txnFsync = realTxnFsync
	t.Cleanup(func() { txnFsync = orig })
}

// The benchmarks can turn the transaction's fsync off. Ordinary tests must
// still get the production hook, which syncs: a closed file can't be synced,
// so a no-op left in place shows up as a nil error.
func TestTxnFsyncDefaultSurvivesTheBenchmarkHooks(t *testing.T) {
	f, err := os.Create(filepath.Join(t.TempDir(), "closed"))
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	syncs := func(when string) {
		t.Helper()
		if txnFsync(f) == nil {
			t.Fatalf("%s: txnFsync does not sync", when)
		}
	}

	syncs("by default")
	t.Run("hooks", func(t *testing.T) {
		benchFsyncOff(t)
		count := benchCountFsyncs(t)
		if err := txnFsync(f); err != nil || count() != 1 {
			t.Fatalf("with fsync off: %v, %d calls counted", err, count())
		}
		useRealFsync(t)
		syncs("with the production hook put back")
	})
	syncs("after the hooks' cleanup")
}
