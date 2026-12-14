// SPDX-License-Identifier: MIT

package docker

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

func sha256Hex(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

// A file of exactly the backup limit hashes as itself; one byte more can't be
// told from content nobody journaled, so it reads as "other". The limit is
// inclusive at both ends of the read.
func TestHashPinnedFileAtTheExactLimit(t *testing.T) {
	setInt64(t, &txnMaxBackupFile, 4)
	dir := t.TempDir()
	pin := gapsPinned(t, dir)
	for name, content := range map[string]string{"at.txt": "abcd", "over.txt": "abcde", "under.txt": "abc"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct {
		rel, wantSum string
	}{
		{"at.txt", sha256Hex("abcd")},
		{"under.txt", sha256Hex("abc")},
		{"over.txt", "other"},
	} {
		sum, present, err := hashPinnedFile(pin, tc.rel)
		if err != nil || !present || sum != tc.wantSum {
			t.Fatalf("hashPinnedFile(%q) = %q, %v, %v; want %q, true, nil", tc.rel, sum, present, err, tc.wantSum)
		}
	}
}

// A backup is hashed whole up to the backup limit, never a byte short of it.
func TestHashBackupCoversTheWholeFileAtTheLimit(t *testing.T) {
	setInt64(t, &txnMaxBackupFile, 4)
	opDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(opDir, "0000.bak"), []byte("abcd"), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := hashBackup(opDir, "0000.bak", nil)
	if err != nil || got != sha256Hex("abcd") {
		t.Fatalf("hashBackup = %q, %v; want the hash of all four bytes", got, err)
	}
}

// A recovery that restores nothing leaves a rolling_back journal rolling_back.
// Writing it back as applying would make the next attempt see every file at
// its applied state and roll the update forward instead of finishing the
// rollback.
func TestFailedRecoveryOfARollbackKeepsItRollingBack(t *testing.T) {
	stacks, state := failedRollback(t, 0)
	setTxnFsync(t, func(f *os.File) error {
		if strings.Contains(f.Name(), ".portwing-r") {
			return syscall.EIO
		}
		return f.Sync()
	})
	journalManager(stacks, state)
	setTxnFsync(t, nil)
	if len(opDirs(t, state)) != 1 {
		t.Fatalf("op dirs = %v, want the unresolved one kept", opDirs(t, state))
	}
	if got := readTxnJournalState(t, state); got != txnRollingBack {
		t.Fatalf("journal state after the failed recovery = %q, want %q", got, txnRollingBack)
	}
	requireStackFile(t, stacks, "compose.yaml", "new compose\n")
	logs := captureWarnings(t)
	journalManager(stacks, state)
	requireStackFile(t, stacks, "compose.yaml", "old compose\n")
	requireStackFile(t, stacks, "conf/keep.txt", "old keep\n")
	requireRetired(t, state, logs)
	if strings.Contains(logs.String(), "kept as they are") {
		t.Fatalf("a rollback in progress must not roll forward:\n%s", logs)
	}
}
