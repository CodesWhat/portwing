// SPDX-License-Identifier: MIT

package docker

import (
	"os"
	"slices"
	"syscall"
	"testing"
)

// Retaining can push out an older retained directory, which may be a file's only
// copy, so a journal counting no backups gets a second check after a read error.
func TestRecoveryChecksUnarmedFilesTwiceBeforeRetaining(t *testing.T) {
	const older, newer = "00000000000000a1", "00000000000000a2"
	for _, tc := range []struct {
		name     string
		failures int
		retained bool
	}{
		{"the first read fails", 1, false},
		{"both reads fail", 2, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stacks, state := journalFixture(t)
			crashUpdate(t, journalManager(stacks, state), "backup", 1)
			setInt(t, &txnMaxRetained, 2)
			seedRetained(t, state, older, 1, 1)
			seedRetained(t, state, newer, 2, 1)
			before := txnTreeSnapshot(t, stacks)

			orig, failures := txnOpenPinned, tc.failures
			txnOpenPinned = func(pin *os.File, rel string) (*os.File, error) {
				if failures > 0 {
					failures--
					return nil, syscall.EIO
				}
				return orig(pin, rel)
			}
			t.Cleanup(func() { txnOpenPinned = orig })
			logs := captureSlog(t)
			journalManager(stacks, state)

			requireSameTxnTree(t, txnTreeSnapshot(t, stacks), before)
			if failures != 0 {
				t.Errorf("%d planned read errors never happened", failures)
			}
			if dirs := opDirs(t, state); len(dirs) != 0 {
				t.Fatalf("op dirs = %v, want none\n%s", dirs, logs)
			}
			got := retainedOps(t, state)
			if tc.retained {
				if len(got) != 2 || slices.Contains(got, older) || !slices.Contains(got, newer) {
					t.Errorf("retained = %v, want %s and the new one\n%s", got, newer, logs)
				}
				return
			}
			if !slices.Equal(got, []string{older, newer}) {
				t.Errorf("retained = %v, want only the seeded two\n%s", got, logs)
			}
		})
	}
}
