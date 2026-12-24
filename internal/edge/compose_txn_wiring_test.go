// SPDX-License-Identifier: MIT

package edge

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/codeswhat/portwing/internal/adapter/drydock"
	"github.com/codeswhat/portwing/internal/config"
	"github.com/codeswhat/portwing/internal/docker"
)

func TestNewClientRecoversComposeTransactionsFromTheStateDir(t *testing.T) {
	stacks := filepath.Join(t.TempDir(), "stacks")
	state := t.TempDir()
	abs, err := filepath.Abs(stacks)
	if err != nil {
		t.Fatal(err)
	}
	// A committed transaction an agent killed while removing its backups left.
	op := filepath.Join(state, "compose-txn", "0123456789abcdef")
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

	cfg := &config.Config{StacksDir: stacks, StateDir: state}
	NewClient(cfg, &docker.Client{}, drydock.NewAdapter(nil, "test-agent", drydock.AgentInfo{}), nil)
	if _, err := os.Stat(op); !os.IsNotExist(err) {
		t.Fatalf("NewClient did not recover the compose transaction in STATE_DIR: %v", err)
	}
}
