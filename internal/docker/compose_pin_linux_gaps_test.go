// SPDX-License-Identifier: MIT

//go:build linux

package docker

import (
	"os"
	"strings"
	"testing"
)

func TestPinnedLoadDirNamesThePinnedDirectoryByDescriptor(t *testing.T) {
	dir := t.TempDir()
	f, err := os.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	got := pinnedLoadDir(f)
	if !strings.HasPrefix(got, "/proc/self/fd/") {
		t.Errorf("pinnedLoadDir = %q, want the descriptor path", got)
	}
	_ = f.Close()
	// A descriptor that can't be inspected leaves the caller to read by path.
	if got := pinnedLoadDir(f); got != "" {
		t.Errorf("pinnedLoadDir of a closed file = %q, want none", got)
	}
}
