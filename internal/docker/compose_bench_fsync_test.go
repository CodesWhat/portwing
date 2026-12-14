// SPDX-License-Identifier: MIT

package docker

import (
	"os"
	"sync/atomic"
	"testing"
)

// benchFsyncOff makes every durability fsync a no-op for the benchmark, so the
// rest of the cost shows. The fsyncs that run are what the transaction code
// needs for crash safety; this is a measuring aid and nothing else.
func benchFsyncOff(b testing.TB) {
	b.Helper()
	old := txnFsync
	txnFsync = func(*os.File) error { return nil }
	b.Cleanup(func() { txnFsync = old })
}

// benchCountFsyncs counts the fsyncs the transaction code issues from now on,
// and returns the count so far. It wraps whatever txnFsync is in force.
func benchCountFsyncs(b testing.TB) func() int64 {
	b.Helper()
	old := txnFsync
	var n atomic.Int64
	txnFsync = func(f *os.File) error {
		n.Add(1)
		return old(f)
	}
	b.Cleanup(func() { txnFsync = old })
	return n.Load
}
