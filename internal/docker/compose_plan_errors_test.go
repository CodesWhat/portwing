// SPDX-License-Identifier: MIT

package docker

import (
	"errors"
	"io/fs"
	"os"
	"strings"
	"testing"
)

type failedComposeRead struct{ fs.File }

func (failedComposeRead) Read([]byte) (int, error) { return 0, fs.ErrPermission }

func TestCappedComposeReadErrors(t *testing.T) {
	f, err := os.CreateTemp(t.TempDir(), "compose-*.yaml")
	if err != nil {
		t.Fatal(err)
	}
	if data, err := readCappedRegular(failedComposeRead{f}, 128); !errors.Is(err, fs.ErrPermission) || data != nil {
		t.Fatalf("failed read returned %q, %v", data, err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	if data, err := readCappedRegular(f, 128); err == nil || data != nil {
		t.Fatalf("closed file returned %q, %v", data, err)
	}
}

func TestComposePlanInvalidInputs(t *testing.T) {
	cm := &ComposeManager{stacksDir: t.TempDir()}
	if cmd, err := cm.commandFor(t.Context(), ComposeRequest{Operation: "invalid"}, &composePlan{}); err == nil || cmd != nil {
		t.Fatalf("invalid operation returned %v, %v", cmd, err)
	}
	var txn stackTxn
	defer txn.rollback()
	if err := cm.writeStackFilesTxn(ComposeRequest{StackDir: "../other"}, &txn); err == nil || !strings.Contains(err.Error(), "resolving stack directory") {
		t.Fatalf("invalid stack directory returned %v", err)
	}
}

func TestComposeGuardRejectsInvalidDirectories(t *testing.T) {
	cm, stack, _ := guardFixture(t, "services: {}\n", nil)
	req := guardReq()
	req.StackDir = stack
	if plan, err := runGuard(t, cm, req, ""); err == nil || plan != nil {
		t.Fatalf("absolute stack directory returned %v, %v", plan, err)
	}
	cm.stacksDir = stack + "/absent"
	if plan, err := runGuard(t, cm, guardReq(), ""); err == nil || plan != nil {
		t.Fatalf("missing stacks directory returned %v, %v", plan, err)
	}
}

func TestComposeGuardProjectNameFailure(t *testing.T) {
	cm, stack, _ := guardFixture(t, "services: {}\n", nil)
	plan, err := cm.guardComposeInputsPinned(t.Context(), guardReq(), cm.buildEnv(), nil, func(g *composeGuard, files []string) (string, error) {
		dir := g.real
		if dir != stack || len(files) != 1 {
			t.Fatalf("unexpected project inputs %q, %v", dir, files)
		}
		return "", fs.ErrPermission
	})
	if plan != nil || !errors.Is(err, fs.ErrPermission) {
		t.Fatalf("project name failure returned %v, %v", plan, err)
	}
}
