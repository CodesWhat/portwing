package docker

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// crashApplied leaves a transaction whose files are all applied and whose
// journal still says applying, the way a process killed before the launch does.
// It returns the stacks and state directories, without recovery having run.
func crashApplied(t *testing.T) (stacks, state string) {
	t.Helper()
	stacks, state = journalFixture(t)
	crashAtStep(t, journalManager(stacks, state), "synced", 0)
	if len(opDirs(t, state)) != 1 {
		t.Fatalf("op dirs = %v, want one", opDirs(t, state))
	}
	return stacks, state
}

func readStackFile(t *testing.T, stacks, rel string) (string, bool) {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(stacks, "app", rel))
	if os.IsNotExist(err) {
		return "", false
	}
	if err != nil {
		t.Fatal(err)
	}
	return string(b), true
}

func requireStackFile(t *testing.T, stacks, rel, want string) {
	t.Helper()
	got, ok := readStackFile(t, stacks, rel)
	if !ok || got != want {
		t.Fatalf("%s = %q (present %v), want %q", rel, got, ok, want)
	}
}

func requireNoStackFile(t *testing.T, stacks, rel string) {
	t.Helper()
	if got, ok := readStackFile(t, stacks, rel); ok {
		t.Fatalf("%s = %q, want it absent", rel, got)
	}
}

func writeStackFile(t *testing.T, stacks, rel, data string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(stacks, "app", rel), []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestRecoveryRestoresFilesStillHoldingTheAppliedContent(t *testing.T) {
	stacks, state := crashApplied(t)
	requireStackFile(t, stacks, "compose.yaml", "new compose\n")
	requireNoStackFile(t, stacks, ".env.drydock")
	logs := captureWarnings(t)
	journalManager(stacks, state)
	requireStackFile(t, stacks, "compose.yaml", "old compose\n")
	requireStackFile(t, stacks, "conf/keep.txt", "old keep\n")
	// Removed by the transaction and still gone: put back.
	requireStackFile(t, stacks, ".env.drydock", "OLD=1\n")
	// Created by the transaction and still its content: removed.
	requireNoStackFile(t, stacks, "a/b/c.conf")
	if strings.Contains(logs.String(), "changed after an interrupted update") {
		t.Fatalf("unexpected changed-file warning:\n%s", logs)
	}
	if left := opDirs(t, state); len(left) != 0 {
		t.Fatalf("op dirs after recovery = %v", left)
	}
}

func TestRecoveryLeavesFilesWrittenAfterTheInterruptedUpdate(t *testing.T) {
	stacks, state := crashApplied(t)
	// Another version deployed newer revisions after the crash.
	writeStackFile(t, stacks, "compose.yaml", "newer compose\n")
	writeStackFile(t, stacks, ".env.drydock", "NEWER=1\n")
	writeStackFile(t, stacks, "a/b/c.conf", "newer created\n")
	logs := captureWarnings(t)
	journalManager(stacks, state)
	requireStackFile(t, stacks, "compose.yaml", "newer compose\n")
	requireStackFile(t, stacks, ".env.drydock", "NEWER=1\n")
	requireStackFile(t, stacks, "a/b/c.conf", "newer created\n")
	// The file nobody touched is still undone.
	requireStackFile(t, stacks, "conf/keep.txt", "old keep\n")
	out := logs.String()
	for _, want := range []string{"changed after an interrupted update", "file=compose.yaml", "file=.env.drydock", "stack=app"} {
		if !strings.Contains(out, want) {
			t.Fatalf("warning log missing %q:\n%s", want, out)
		}
	}
	if left := opDirs(t, state); len(left) != 0 {
		t.Fatalf("the journal counts as resolved, op dirs = %v", left)
	}
}

func TestRecoveryLeavesAFileAlreadyEqualToTheOriginal(t *testing.T) {
	stacks, state := crashApplied(t)
	writeStackFile(t, stacks, "compose.yaml", "old compose\n")
	logs := captureWarnings(t)
	journalManager(stacks, state)
	requireStackFile(t, stacks, "compose.yaml", "old compose\n")
	if strings.Contains(logs.String(), "file=compose.yaml") {
		t.Fatalf("a file equal to the original shouldn't warn:\n%s", logs)
	}
	requireStackFile(t, stacks, "conf/keep.txt", "old keep\n")
}

func TestRecoveryHandlesCreatedAndRemovedFilesThatChanged(t *testing.T) {
	t.Run("created file already gone", func(t *testing.T) {
		stacks, state := crashApplied(t)
		if err := os.Remove(filepath.Join(stacks, "app", "a", "b", "c.conf")); err != nil {
			t.Fatal(err)
		}
		logs := captureWarnings(t)
		journalManager(stacks, state)
		requireNoStackFile(t, stacks, "a/b/c.conf")
		requireStackFile(t, stacks, "compose.yaml", "old compose\n")
		if strings.Contains(logs.String(), "c.conf") {
			t.Fatalf("nothing to warn about:\n%s", logs)
		}
	})
	t.Run("replaced file deleted since", func(t *testing.T) {
		// Nothing newer is there to lose, so the previous file comes back.
		stacks, state := crashApplied(t)
		if err := os.Remove(filepath.Join(stacks, "app", "conf", "keep.txt")); err != nil {
			t.Fatal(err)
		}
		journalManager(stacks, state)
		requireStackFile(t, stacks, "conf/keep.txt", "old keep\n")
	})
	t.Run("removed file rewritten with the original", func(t *testing.T) {
		stacks, state := crashApplied(t)
		writeStackFile(t, stacks, ".env.drydock", "OLD=1\n")
		journalManager(stacks, state)
		requireStackFile(t, stacks, ".env.drydock", "OLD=1\n")
	})
}

func TestRecoveryOfAJournalWithoutHashesRestoresNothing(t *testing.T) {
	stacks, state := crashApplied(t)
	path := filepath.Join(state, composeTxnDirName, opDirs(t, state)[0], txnJournalName)
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var j map[string]any
	if err := json.Unmarshal(data, &j); err != nil {
		t.Fatal(err)
	}
	for _, c := range j["changes"].([]any) {
		delete(c.(map[string]any), "hashed")
		delete(c.(map[string]any), "applied")
	}
	if data, err = json.Marshal(j); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	logs := captureWarnings(t)
	journalManager(stacks, state)
	requireStackFile(t, stacks, "compose.yaml", "new compose\n")
	requireStackFile(t, stacks, "conf/keep.txt", "new keep\n")
	requireStackFile(t, stacks, "a/b/c.conf", "created\n")
	requireNoStackFile(t, stacks, ".env.drydock")
	if !strings.Contains(logs.String(), "records no hash") {
		t.Fatalf("no warning for the old journal:\n%s", logs)
	}
	if left := opDirs(t, state); len(left) != 0 {
		t.Fatalf("op dirs after recovery = %v", left)
	}
}
