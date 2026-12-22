// SPDX-License-Identifier: MIT

//go:build unix && (amd64 || arm64)

package server

import (
	"syscall"
	"testing"
)

func TestArgon2idVerifyRejectsOversizedHash(t *testing.T) {
	t.Parallel()
	const size = 1<<32 + 1
	// make([]byte, size) is not free even though the test never reads it. In a
	// full package run the Go heap reuses dirty spans and zeroes them, which
	// commits 4 GiB of RSS and gets the test binary OOM-killed under a 2 GiB
	// cap. An anonymous private mapping sits outside the Go heap, the runtime
	// never zeroes it, and its pages stay uncommitted until touched. Verify
	// rejects on len alone, so the bytes are never read.
	hash, err := syscall.Mmap(-1, 0, size, syscall.PROT_READ, syscall.MAP_ANON|syscall.MAP_PRIVATE)
	if err != nil {
		t.Skipf("cannot map %d bytes for an oversized hash: %v", size, err)
	}
	t.Cleanup(func() {
		if err := syscall.Munmap(hash); err != nil {
			t.Errorf("munmap: %v", err)
		}
	})
	p := &Argon2idParams{Hash: hash}
	if p.Verify("anything") {
		t.Fatal("a hash longer than uint32 max must never verify")
	}
}
