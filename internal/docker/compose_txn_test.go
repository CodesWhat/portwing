// SPDX-License-Identifier: MIT

package docker

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func txnFixture(t *testing.T) (*ComposeManager, string) {
	t.Helper()
	cm := &ComposeManager{stacksDir: t.TempDir()}
	dir := filepath.Join(cm.stacksDir, "app")
	if err := os.MkdirAll(dir, 0o750); err != nil {
		t.Fatal(err)
	}
	return cm, dir
}

func readText(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func TestStackTxnRollbackRestoresThePreviousStack(t *testing.T) {
	cm, dir := txnFixture(t)
	if err := os.WriteFile(filepath.Join(dir, "compose.yaml"), []byte("old\n"), 0o640); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, ".env.drydock"), []byte("OLD=1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	req := ComposeRequest{StackName: "app", Files: map[string]string{"compose.yaml": "new\n", "a/b/c.conf": "x\n"}, EnvVars: map[string]string{"N": "1"}}

	var txn stackTxn
	if err := cm.writeStackFilesTxn(req, &txn); err != nil {
		t.Fatal(err)
	}
	if err := cm.removeEnvFileTxn(ComposeRequest{StackName: "app"}, &txn); err != nil {
		t.Fatal(err)
	}
	if got := readText(t, filepath.Join(dir, "compose.yaml")); got != "new\n" {
		t.Fatalf("compose.yaml = %q before rollback", got)
	}
	if _, err := os.Stat(filepath.Join(dir, ".env.drydock")); err == nil {
		t.Fatal(".env.drydock survived its removal")
	}

	txn.rollback()
	if got := readText(t, filepath.Join(dir, "compose.yaml")); got != "old\n" {
		t.Fatalf("compose.yaml = %q after rollback", got)
	}
	if info, err := os.Stat(filepath.Join(dir, "compose.yaml")); err != nil || info.Mode().Perm() != 0o640 {
		t.Fatalf("restored mode = %v, %v", info, err)
	}
	if got := readText(t, filepath.Join(dir, ".env.drydock")); got != "OLD=1\n" {
		t.Fatalf(".env.drydock = %q after rollback", got)
	}
	if _, err := os.Stat(filepath.Join(dir, "a")); err == nil {
		t.Fatal("a directory the transaction created is still there")
	}
	if left := stagedTempFiles(t, dir); len(left) != 0 {
		t.Fatalf("leftover files: %v", left)
	}
	// Both finishers are no-ops once one has run.
	txn.rollback()
	txn.commit()
}

func TestStackTxnCommitDropsTheBackups(t *testing.T) {
	cm, dir := txnFixture(t)
	if err := os.WriteFile(filepath.Join(dir, "compose.yaml"), []byte("old\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	var txn stackTxn
	if err := cm.writeStackFilesTxn(ComposeRequest{StackName: "app", Files: map[string]string{"compose.yaml": "new\n"}}, &txn); err != nil {
		t.Fatal(err)
	}
	txn.commit()
	txn.rollback() // nothing left to undo
	if got := readText(t, filepath.Join(dir, "compose.yaml")); got != "new\n" {
		t.Fatalf("compose.yaml = %q", got)
	}
	if left := stagedTempFiles(t, dir); len(left) != 0 {
		t.Fatalf("leftover files: %v", left)
	}
}

func TestStackTxnRemoveHandlesMissingAndDirectory(t *testing.T) {
	cm, dir := txnFixture(t)
	var txn stackTxn
	if err := cm.removeEnvFileTxn(ComposeRequest{StackName: "app"}, &txn); err != nil {
		t.Fatalf("a missing .env.drydock is not an error: %v", err)
	}
	if err := os.MkdirAll(filepath.Join(dir, ".env.drydock", "x"), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := cm.removeEnvFileTxn(ComposeRequest{StackName: "app"}, &txn); err == nil {
		t.Fatal("removing a non-empty directory named .env.drydock succeeded")
	}
	txn.rollback()

	// With the stacks directory gone there is nothing to remove.
	gone := &ComposeManager{stacksDir: filepath.Join(t.TempDir(), "missing")}
	var none stackTxn
	if err := gone.removeEnvFileTxn(ComposeRequest{StackName: "app"}, &none); err != nil {
		t.Fatalf("missing stacks directory: %v", err)
	}
}

func TestCopyRootedKeepsContentAndMode(t *testing.T) {
	dir := t.TempDir()
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = root.Close() }()
	if err := os.WriteFile(filepath.Join(dir, "src"), []byte("data"), 0o640); err != nil {
		t.Fatal(err)
	}
	if err := copyRooted(root, "src", "dst"); err != nil {
		t.Fatal(err)
	}
	if got := readText(t, filepath.Join(dir, "dst")); got != "data" {
		t.Fatalf("dst = %q", got)
	}
	if info, err := os.Stat(filepath.Join(dir, "dst")); err != nil || info.Mode().Perm() != 0o640 {
		t.Fatalf("mode = %v, %v", info, err)
	}
	if err := copyRooted(root, "src", "dst"); err == nil {
		t.Fatal("copy over an existing backup succeeded")
	}
	if err := copyRooted(root, "missing", "dst2"); err == nil {
		t.Fatal("copy of a missing file succeeded")
	}
}

func TestStackTxnReplaceReportsBackupFailure(t *testing.T) {
	cm, dir := txnFixture(t)
	if err := os.WriteFile(filepath.Join(dir, "compose.yaml"), []byte("old\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	// Every backup name collides, so neither a link nor a copy can be made.
	if err := os.WriteFile(filepath.Join(dir, ".compose.yaml.portwing-bak-fixed"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	orig := stagingSuffix
	stagingSuffix = func() string { return "fixed" }
	t.Cleanup(func() { stagingSuffix = orig })

	var txn stackTxn
	err := cm.writeStackFilesTxn(ComposeRequest{StackName: "app", Files: map[string]string{"compose.yaml": "new\n"}}, &txn)
	if err == nil || !strings.Contains(err.Error(), "backup") {
		t.Fatalf("err = %v, want a backup failure", err)
	}
	txn.rollback()
	if got := readText(t, filepath.Join(dir, "compose.yaml")); got != "old\n" {
		t.Fatalf("compose.yaml = %q, want the old content", got)
	}
}
