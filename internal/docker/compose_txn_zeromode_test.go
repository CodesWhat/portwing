// SPDX-License-Identifier: MIT

package docker

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

// A journal records the mode of the file an update replaced, and recovery puts
// that file back with it. Mode 0 is a mode like any other (a missing "mode"
// decodes to it, and a stack file that root made unreadable has it), so a
// restored file without a read bit is recovery doing what the journal says. The
// fuzz harness once read the file back as a plain user and failed on the
// permission error (run 49427920122, input cd7b591ee36b6062); this checks the
// mode instead.
func TestRecoverRestoresTheRecordedModeWhenItHasNoReadBit(t *testing.T) {
	world, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	stacks := filepath.Join(world, "stacks")
	app := filepath.Join(stacks, "app")
	txnDir := filepath.Join(world, "state", composeTxnDirName)
	opDir := filepath.Join(txnDir, txnFuzzOp)
	for _, dir := range []string{app, opDir} {
		if err := os.MkdirAll(dir, 0o750); err != nil {
			t.Fatal(err)
		}
	}
	info, err := os.Stat(app)
	if err != nil {
		t.Fatal(err)
	}
	id, ok := dirIDOf(info)
	if !ok {
		t.Skip("directory identities are not available")
	}
	const oldText, newText = "old compose\n", "new compose\n"
	sum := sha256.Sum256([]byte(newText))
	oldSize, newSize := int64(len(oldText)), int64(len(newText))
	appliedMode := uint32(0o600)
	journal, err := json.Marshal(txnJournal{
		Version:   txnJournalVersion,
		StacksDir: stacks,
		Own:       "app",
		OwnID:     &id,
		State:     txnRollingBack,
		Backed:    1,
		Changes: []stackChange{{
			Rel:         "compose.yaml",
			Backup:      backupName(0),
			Mode:        0, // the previous file had no permission bits
			Staged:      ".portwing-0000000000a1",
			Restore:     ".portwing-r0000000000a1",
			Hashed:      true,
			Applied:     hex.EncodeToString(sum[:]),
			AppliedSize: &newSize,
			BackupSize:  &oldSize,
			AppliedMode: &appliedMode,
		}},
		Dirs: []string{},
	})
	if err != nil {
		t.Fatal(err)
	}
	for path, data := range map[string]string{
		filepath.Join(opDir, txnJournalName): string(sealJournal(journal)),
		filepath.Join(opDir, backupName(0)):  oldText,
		filepath.Join(app, "compose.yaml"):   newText,
	} {
		if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	(&ComposeManager{stacksDir: stacks, txnDir: txnDir}).RecoverComposeTxns()

	live := filepath.Join(app, "compose.yaml")
	got, err := os.Lstat(live)
	if err != nil {
		t.Fatal(err)
	}
	if got.Mode().Perm() != 0 {
		t.Fatalf("restored mode = %v, want the recorded 0", got.Mode().Perm())
	}
	// Read it with the read bit given back, to check what was restored.
	if err := os.Chmod(live, 0o600); err != nil {
		t.Fatal(err)
	}
	if text := readText(t, live); text != oldText {
		t.Fatalf("compose.yaml = %q, want the previous content", text)
	}
	if _, err := os.Stat(opDir); err == nil {
		t.Fatal("the settled operation directory is still there")
	}
}
