// SPDX-License-Identifier: MIT

package docker

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/compose-spec/compose-go/v2/consts"
)

// retainedMarkerOfSize is a valid marker padded with trailing whitespace to
// exactly size bytes.
func retainedMarkerOfSize(size int) []byte {
	base := `{"version":1,"seq":1,"at":"2026-01-01T00:00:00Z"}`
	return []byte(base + strings.Repeat(" ", size-len(base)))
}

// A marker of exactly the size limit is read whole, one byte over is refused as
// too large (not read short and parsed).
func TestRetainedMarkerAtTheExactSizeLimit(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, txnRetainedMarkerName)
	if err := os.WriteFile(path, retainedMarkerOfSize(txnRetainedMarkerMax), 0o600); err != nil {
		t.Fatal(err)
	}
	if m, ok := readRetainedMarker(dir); !ok || m.Seq != 1 {
		t.Fatalf("a marker of exactly the limit: %+v, ok = %v", m, ok)
	}
	if err := os.WriteFile(path, retainedMarkerOfSize(txnRetainedMarkerMax+1), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := loadRetainedMarker(dir); err == nil || !strings.Contains(err.Error(), "too large") {
		t.Fatalf("a marker one byte over the limit: %v", err)
	}
}

// A retained directory holding exactly the byte budget is within it: no
// over-the-bound warning.
func TestPruneRetainedAtTheExactByteBudgetDoesNotWarn(t *testing.T) {
	state := t.TempDir()
	retained := filepath.Join(state, txnRetainedDirName)
	dir := seedRetained(t, state, "00000000000000a1", 1, 400)
	size := dirBytes(dir)
	setInt64(t, &txnMaxRetainedBytes, size)
	logs := captureWarnings(t)
	pruneRetained(retained, "")
	if strings.Contains(logs.String(), "over their size bound") {
		t.Fatalf("a directory exactly at the budget was reported over it:\n%s", logs)
	}
	setInt64(t, &txnMaxRetainedBytes, size-1)
	pruneRetained(retained, "")
	if !strings.Contains(logs.String(), "over their size bound") {
		t.Fatalf("a directory one byte over the budget was not reported:\n%s", logs)
	}
}

// A recorded size of zero and permission bits up to 0777 are valid.
func TestJournalValidateAcceptsTheLimitsOfRecordedSizesAndModes(t *testing.T) {
	zero, mode := int64(0), uint32(0o777)
	const staged = ".portwing-0000000000a1"
	j := txnJournal{Version: txnJournalVersion, Own: "app", Dirs: []string{},
		Changes: []stackChange{{Rel: "a", Staged: staged, AppliedSize: &zero, BackupSize: &zero, AppliedMode: &mode}}}
	if err := j.validate(); err != nil {
		t.Fatalf("zero sizes and mode 0777: %v", err)
	}
	neg, over := int64(-1), uint32(0o1000)
	for name, c := range map[string]stackChange{
		"negative applied size": {Rel: "a", Staged: staged, AppliedSize: &neg},
		"negative backup size":  {Rel: "a", Staged: staged, BackupSize: &neg},
		"mode past the bits":    {Rel: "a", Staged: staged, AppliedMode: &over},
	} {
		bad := j
		bad.Changes = []stackChange{c}
		if err := bad.validate(); err == nil {
			t.Fatalf("%s: accepted", name)
		}
	}
}

// recordEffectiveModes writes the journal and only then clears modesDirty; a
// failed write is returned and leaves it set.
func TestRecordEffectiveModesClearsTheFlagOnlyOnSuccess(t *testing.T) {
	newTxn := func() (*stackTxn, *uint32) {
		applied := uint32(0o644)
		return &stackTxn{
			opDir:      t.TempDir(),
			own:        "app",
			changes:    []stackChange{{Rel: "f", Staged: "f.tmp", AppliedMode: &applied}},
			effective:  map[string]uint32{"f.tmp": 0o600},
			modesDirty: true,
		}, &applied
	}
	txn, _ := newTxn()
	if err := txn.recordEffectiveModes(); err != nil {
		t.Fatal(err)
	}
	if txn.modesDirty {
		t.Fatal("modesDirty still set after the journal was written")
	}
	if got := *txn.changes[0].AppliedMode; got != 0o600 {
		t.Fatalf("recorded mode = %o, want 600", got)
	}

	failing, _ := newTxn()
	old := txnFsync
	txnFsync = func(*os.File) error { return errors.New("disk full") }
	t.Cleanup(func() { txnFsync = old })
	if err := failing.recordEffectiveModes(); err == nil {
		t.Fatal("a failed journal write was not reported")
	}
	if !failing.modesDirty {
		t.Fatal("modesDirty cleared although the journal was not written")
	}
}

// labelModeEnv of an empty environment is just the disable switch.
func TestLabelModeEnvOfAnEmptyEnvironment(t *testing.T) {
	want := consts.ComposeDisableDefaultEnvFile + "=true"
	for name, env := range map[string][]string{"nil": nil, "empty": {}} {
		got := labelModeEnv(env)
		if len(got) != 1 || got[0] != want {
			t.Fatalf("%s: labelModeEnv = %v, want [%s]", name, got, want)
		}
	}
}
