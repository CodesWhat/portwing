// SPDX-License-Identifier: MIT

package server

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

// seedCommittedComposeTxn leaves a committed compose transaction for stacksDir
// in stateDir, the way an agent killed while removing its backups does. Any
// agent whose constructor recovers transactions from stateDir removes it.
func seedCommittedComposeTxn(t *testing.T, stateDir, stacksDir string) string {
	t.Helper()
	abs, err := filepath.Abs(stacksDir)
	if err != nil {
		t.Fatal(err)
	}
	op := filepath.Join(stateDir, "compose-txn", "0123456789abcdef")
	if err := os.MkdirAll(op, 0o700); err != nil {
		t.Fatal(err)
	}
	data, err := json.Marshal(map[string]any{
		"version": 2, "stacksDir": abs, "own": "app", "state": "committed",
		"backed": 0, "changes": []any{}, "dirs": []any{},
	})
	if err != nil {
		t.Fatal(err)
	}
	// The journal ends with its checksum line.
	data = fmt.Appendf(data, "\nsha256:%x\n", sha256.Sum256(data))
	if err := os.WriteFile(filepath.Join(op, "journal.json"), data, 0o600); err != nil {
		t.Fatal(err)
	}
	return op
}

func TestNewServerRecoversComposeTransactionsFromTheStateDir(t *testing.T) {
	client, stop := newStubDockerClient(t)
	defer stop()
	cfg := minimalConfig()
	cfg.StacksDir = filepath.Join(t.TempDir(), "stacks")
	cfg.StateDir = t.TempDir()
	op := seedCommittedComposeTxn(t, cfg.StateDir, cfg.StacksDir)

	if _, err := NewServer(cfg, client, &stubServerAdapter{}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(op); !os.IsNotExist(err) {
		t.Fatalf("NewServer did not recover the compose transaction in STATE_DIR: %v", err)
	}
}
