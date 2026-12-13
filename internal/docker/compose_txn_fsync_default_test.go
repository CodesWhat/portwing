// SPDX-License-Identifier: MIT

package docker

import (
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
)

// realTxnFsync is the production hook, read before init swaps it out.
var realTxnFsync = txnFsync

// useRealFsync puts the production hook back for one test or benchmark.
func useRealFsync(t testing.TB) {
	t.Helper()
	orig := txnFsync
	txnFsync = realTxnFsync
	t.Cleanup(func() { txnFsync = orig })
}

// The package's tests run with the transaction's fsync hook off. Nothing here
// can cut the power, so a real fsync proves nothing the order checks don't, and
// it costs a full-device flush per step on a Mac and the same on a busy CI disk.
// With it on, the compose tests were about half of the package's wall time, and
// Gremlins reruns the package once per mutant.
//
// Tests that are about durability install their own hook (setTxnFsync, or a
// wrapper that counts or fails calls), the "real" benchmark mode puts the
// production hook back, and TestStackTxnRunsWithTheRealFsync runs a whole
// transaction through it so it still has a caller.
func init() {
	txnFsync = func(*os.File) error { return nil }
}

func TestStackTxnRunsWithTheRealFsync(t *testing.T) {
	useRealFsync(t)
	var calls atomic.Int64
	real := txnFsync
	txnFsync = func(f *os.File) error {
		calls.Add(1)
		return real(f)
	}

	stacks, state := journalFixture(t)
	cm := journalManager(stacks, state)
	var txn stackTxn
	if err := applyJournalRequest(cm, &txn); err != nil {
		t.Fatalf("apply: %v", err)
	}
	if err := txn.commit(); err != nil {
		t.Fatalf("commit: %v", err)
	}
	if calls.Load() == 0 {
		t.Fatal("the transaction never synced a file or directory")
	}
	if got := readText(t, filepath.Join(stacks, "app", "compose.yaml")); got != "new compose\n" {
		t.Fatalf("compose.yaml = %q", got)
	}
}
