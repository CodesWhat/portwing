// SPDX-License-Identifier: MIT

package docker

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"sync/atomic"
	"testing"
	"time"
)

// txnBenchCase is one size of update: n files in the stack, or one file of big
// bytes (near the per-file backup cap).
type txnBenchCase struct {
	name string
	n    int
	big  int
}

var txnBenchCases = []txnBenchCase{
	{"files=1", 1, 0},
	{"files=20", 20, 0},
	{"files=200", 200, 0},
	// txnMaxBackupFile is 64 MiB: 60 MiB is the largest file a stack can have and
	// still be backed up with room for the rest of the transaction's budget.
	{"big=60MiB", 1, 60 << 20},
}

// txnBenchRig is a stacks directory holding the stack "app" with a case's
// files, and a state directory for journals.
type txnBenchRig struct {
	cm     *ComposeManager
	stacks string
	state  string
	c      txnBenchCase
	files  []txnFile
	// orig is what the stack holds before the update, data what it writes.
	orig map[string][]byte
	data map[string][]byte
	// timed is set while the benchmark's timer runs, so fsyncs are counted only
	// then; fsyncs is the count.
	timed  atomic.Bool
	fsyncs atomic.Int64
}

func newTxnBenchRig(b *testing.B, c txnBenchCase, mode func(testing.TB)) *txnBenchRig {
	b.Helper()
	benchQuietLog(b)
	mode(b)
	r := &txnBenchRig{c: c, orig: map[string][]byte{}, data: map[string][]byte{}}
	r.stacks = benchStacksDir(b, 1)
	stack := filepath.Join(r.stacks, "app")
	if c.big > 0 {
		payload := make([]byte, c.big)
		for i := range payload {
			payload[i] = byte(i)
		}
		r.orig["compose.yaml"] = payload
		if err := os.WriteFile(filepath.Join(stack, "compose.yaml"), payload, 0o640); err != nil {
			b.Fatal(err)
		}
	} else {
		benchSeedStack(b, stack, c.n)
		for rel, content := range benchStackFiles(c.n) {
			r.orig[rel] = []byte(content)
		}
	}
	// The update writes content that differs from the original, so a restore
	// or a recovery can tell the two apart.
	for rel, data := range r.orig {
		r.data[rel] = append(append([]byte{}, data...), "# applied\n"...)
	}
	rels := make([]string, 0, len(r.data))
	for rel := range r.data {
		rels = append(rels, rel)
	}
	sort.Strings(rels)
	for _, rel := range rels {
		// The journal hashes the content the plan is given, as in production.
		r.files = append(r.files, txnFile{rel: rel, staged: true, data: r.data[rel], mode: 0o640})
	}
	r.state = b.TempDir()
	r.cm = &ComposeManager{stacksDir: r.stacks, composeBin: benchFakeCompose(b)}
	r.cm.txnDir = filepath.Join(r.state, composeTxnDirName)
	old := txnFsync
	txnFsync = func(f *os.File) error {
		if r.timed.Load() {
			r.fsyncs.Add(1)
		}
		return old(f)
	}
	b.Cleanup(func() { txnFsync = old })
	return r
}

// start, stop bracket the timed section.
func (r *txnBenchRig) start(b *testing.B) { r.timed.Store(true); b.StartTimer() }
func (r *txnBenchRig) stop(b *testing.B)  { b.StopTimer(); r.timed.Store(false) }

func (r *txnBenchRig) report(b *testing.B) {
	b.Helper()
	b.ReportMetric(float64(r.fsyncs.Load())/float64(b.N), "fsyncs/op")
}

// open is a transaction on the stack, opened and told its stack as Execute does
// before it plans.
func (r *txnBenchRig) open(b *testing.B) *stackTxn {
	b.Helper()
	t := &stackTxn{}
	if _, err := t.open(r.cm); err != nil {
		b.Fatal(err)
	}
	if err := t.setOwn("app"); err != nil {
		b.Fatal(err)
	}
	return t
}

func (r *txnBenchRig) begin(b *testing.B, t *stackTxn) int {
	b.Helper()
	first, err := t.begin(r.files)
	if err != nil {
		b.Fatal(err)
	}
	return first
}

func (r *txnBenchRig) stage(b *testing.B, t *stackTxn, first int) {
	b.Helper()
	for i, f := range r.files {
		if err := t.stageFile(t.changes[first+i], r.data[f.rel], 0o640); err != nil {
			b.Fatal(err)
		}
	}
}

func (r *txnBenchRig) replace(b *testing.B, t *stackTxn, first int) {
	b.Helper()
	for i := range r.files {
		if err := t.replace(t.changes[first+i]); err != nil {
			b.Fatal(err)
		}
	}
}

// drop ends a transaction without a restore or a commit: its operation
// directory goes and the stack is left as it is, which is where every stage
// benchmark starts from.
func (r *txnBenchRig) drop(b *testing.B, t *stackTxn) {
	b.Helper()
	if t.opDir != "" {
		if _, err := retireOpDir(t.opDir); err != nil {
			b.Fatal(err)
		}
	}
	t.finish()
}

func txnNone(int) bool { return false }
func txnAll(int) bool  { return true }

// txnCheckGone fails when a finished transaction left its operation directory.
// discard and rollback return nothing and only log a failure.
func txnCheckGone(b *testing.B, opDir string) {
	b.Helper()
	if opDir == "" {
		b.Fatal("the transaction had no operation directory")
	}
	if _, err := os.Lstat(opDir); !errors.Is(err, fs.ErrNotExist) {
		b.Fatalf("the operation directory is still there: %v", err)
	}
}

// BenchmarkTxnStage is each stage of a stack update's journal in turn, for 1,
// 20 and 200 files and one file near the backup cap. Every stage starts from
// the state the stage before it leaves; only the named stage is timed.
//
//	begin    plan, first journal write, pin, backups, second journal write
//	apply    stage every file, rename every file into place
//	prepare  sync every directory the update changed
//	promote  journal the commit decision
//	discard  remove the operation directory
//	rollback undo an applied update: restore backups, sync, remove
//	cycle    the whole committed update, begin through discard
//
// prepare and promote can be repeated on one transaction, so it is built once.
// Building it for every iteration would cost thousands of times what they do.
func BenchmarkTxnStage(b *testing.B) {
	for _, mode := range benchSyncModes {
		for _, c := range txnBenchCases {
			for _, stage := range []string{"begin", "apply", "prepare", "promote", "discard", "rollback", "cycle"} {
				// cycle covers discard.
				quick := mode.name == "off" && c.name == "files=20" && stage != "discard"
				benchRun(b, quick, fmt.Sprintf("sync=%s/%s/%s", mode.name, c.name, stage), func(b *testing.B) {
					r := newTxnBenchRig(b, c, mode.set)
					b.ReportAllocs()
					switch stage {
					case "prepare", "promote":
						r.repeatStage(b, stage)
					default:
						r.eachStage(b, stage)
					}
					r.report(b)
					benchCheckFileCount(b, filepath.Join(r.stacks, "app"), len(r.files))
				})
			}
		}
	}
}

// repeatStage times prepare or promote over and over on one applied update.
func (r *txnBenchRig) repeatStage(b *testing.B, stage string) {
	b.Helper()
	t := r.open(b)
	first := r.begin(b, t)
	r.stage(b, t, first)
	r.replace(b, t, first)
	run := t.prepare
	if stage == "promote" {
		if err := t.prepare(); err != nil {
			b.Fatal(err)
		}
		run = t.promote
	}
	r.timed.Store(true)
	for b.Loop() {
		// Both return at once on a transaction already marked committed.
		t.marked = false
		if err := run(); err != nil {
			b.Fatal(err)
		}
	}
	r.timed.Store(false)
	if t.marked != (stage == "promote") {
		b.Fatalf("marked = %t after %s", t.marked, stage)
	}
	r.drop(b, t)
}

// eachStage times a stage that uses up its transaction, so each iteration
// builds one on the original stack.
func (r *txnBenchRig) eachStage(b *testing.B, stage string) {
	b.Helper()
	for b.Loop() {
		b.StopTimer()
		if stage != "begin" && stage != "rollback" {
			txnSetStack(b, r, txnNone)
		}
		t := r.open(b)
		var first int
		if stage != "begin" && stage != "cycle" {
			first = r.begin(b, t)
		}
		if stage == "discard" || stage == "rollback" {
			r.stage(b, t, first)
			r.replace(b, t, first)
		}
		if stage == "discard" {
			if err := t.prepare(); err != nil {
				b.Fatal(err)
			}
			if err := t.promote(); err != nil {
				b.Fatal(err)
			}
		}
		opDir := t.opDir
		r.start(b)
		switch stage {
		case "begin":
			r.begin(b, t)
		case "apply":
			r.stage(b, t, first)
			r.replace(b, t, first)
		case "discard":
			t.discard()
		case "rollback":
			t.rollback()
		case "cycle":
			first = r.begin(b, t)
			opDir = t.opDir
			r.stage(b, t, first)
			r.replace(b, t, first)
			if err := t.prepare(); err != nil {
				b.Fatal(err)
			}
			if err := t.launched(); err != nil {
				b.Fatal(err)
			}
		}
		r.stop(b)
		switch stage {
		case "begin":
			if t.opDir == "" || len(t.changes) != len(r.files) {
				b.Fatalf("begin planned %d changes, want %d", len(t.changes), len(r.files))
			}
			r.drop(b, t)
		case "apply":
			txnCheckStack(b, r, txnAll)
			r.drop(b, t)
		case "rollback":
			txnCheckGone(b, opDir)
			txnCheckStack(b, r, txnNone)
		default:
			txnCheckGone(b, opDir)
		}
		b.StartTimer()
	}
}

// txnLeftover builds one interrupted update's operation directory the way a
// crash leaves it: a real transaction taken as far as its files being applied
// and then let go of with its directory in place. The directory is moved out of
// the transaction directory, where the scan would take it, and its path is
// returned for txnCloneLeftovers.
func txnLeftover(b *testing.B, r *txnBenchRig) string {
	b.Helper()
	t := r.open(b)
	first := r.begin(b, t)
	r.stage(b, t, first)
	r.replace(b, t, first)
	opDir := t.opDir
	t.finish()
	template := filepath.Join(b.TempDir(), "template")
	if err := os.Rename(opDir, template); err != nil {
		b.Fatal(err)
	}
	return template
}

// txnCloneLeftovers makes n operation directories under the transaction
// directory from a template: the same journal and backups under n names. Each
// recovers independently, which is the work the scan does per directory.
//
// A state other than "" is written over the journal's state in every copy.
func txnCloneLeftovers(b *testing.B, r *txnBenchRig, template string, n int, state string) {
	b.Helper()
	entries, err := os.ReadDir(template)
	if err != nil {
		b.Fatal(err)
	}
	type file struct {
		name string
		data []byte
	}
	var files []file
	for _, e := range entries {
		data, err := os.ReadFile(filepath.Join(template, e.Name()))
		if err != nil {
			b.Fatal(err)
		}
		if e.Name() == txnJournalName && state != "" {
			body, err := openJournal(data)
			if err != nil {
				b.Fatal(err)
			}
			var j txnJournal
			if err := json.Unmarshal(body, &j); err != nil {
				b.Fatal(err)
			}
			j.State = state
			if body, err = json.Marshal(j); err != nil {
				b.Fatal(err)
			}
			data = sealJournal(body)
		}
		files = append(files, file{e.Name(), data})
	}
	base := r.cm.txnDir
	if err := os.MkdirAll(base, 0o700); err != nil {
		b.Fatal(err)
	}
	for i := range n {
		var id [8]byte
		id[0], id[6], id[7] = 0xe0, byte(i>>8), byte(i)
		dir := filepath.Join(base, hex.EncodeToString(id[:]))
		if err := os.Mkdir(dir, 0o700); err != nil {
			b.Fatal(err)
		}
		for _, f := range files {
			if err := os.WriteFile(filepath.Join(dir, f.name), f.data, 0o600); err != nil {
				b.Fatal(err)
			}
		}
	}
}

// txnRecoveryCase is one kind of interrupted update the startup scan finds. The
// journal records what the update wrote (hashes), and the scan decides from what
// the stack holds now (planRecovery): every file applied rolls forward, a mix
// restores the applied files, a journal in rolling_back finishes the rollback.
type txnRecoveryCase struct {
	name string
	// state is the journal state written over each copy ("" keeps applying).
	state string
	// files are the stack sizes it runs at.
	files []int
	// before and after say whether file i of the stack holds the applied
	// content (true) or the original (false), before the scan and once it ran.
	before, after func(i int) bool
}

var txnRecoveryCases = []txnRecoveryCase{
	{"roll_forward", "", []int{1, 20},
		func(int) bool { return true }, func(int) bool { return true }},
	// The first file is applied, the rest are at their original content: a crash
	// between renames (the journal applies its changes in order). The scan
	// restores the applied one. The other way round, a later file applied and an
	// earlier one not, is out of order: someone wrote the stack, and nothing is
	// restored.
	{"restore_mixed", "", []int{2, 20},
		func(i int) bool { return i == 0 }, func(int) bool { return false }},
	{"rolling_back", txnRollingBack, []int{1, 20},
		func(int) bool { return true }, func(int) bool { return false }},
	// Only retired: the stack is not looked at.
	{"committed", txnCommitted, []int{1},
		func(int) bool { return true }, func(int) bool { return true }},
}

// txnSetStack writes each file of the stack with its original or applied
// content, as the case's before function says.
func txnSetStack(b *testing.B, r *txnBenchRig, applied func(int) bool) {
	b.Helper()
	for i, f := range r.files {
		content := r.orig[f.rel]
		if applied(i) {
			content = r.data[f.rel]
		}
		if err := os.WriteFile(filepath.Join(r.stacks, "app", f.rel), content, 0o640); err != nil {
			b.Fatal(err)
		}
	}
}

// txnCheckStack fails the benchmark when the stack is not where the caller says
// it should be, so a benchmark can't drift onto another path and keep
// reporting numbers for it.
func txnCheckStack(b *testing.B, r *txnBenchRig, applied func(int) bool) {
	b.Helper()
	for i, f := range r.files {
		want := r.orig[f.rel]
		if applied(i) {
			want = r.data[f.rel]
		}
		got, err := os.ReadFile(filepath.Join(r.stacks, "app", f.rel))
		if err != nil {
			b.Fatal(err)
		}
		if !bytes.Equal(got, want) {
			b.Fatalf("%s: the stack has the wrong content (want applied=%t)", f.rel, applied(i))
		}
	}
}

// BenchmarkTxnRecovery is the startup scan of the transaction directory with 1,
// 50 and 500 leftover operation directories, each an interrupted update of an
// "app" stack with a journal that hashes what it wrote:
//
//	roll_forward   every file already applied: kept as it is, the journal retired
//	restore_mixed  the first file applied, the rest original: the applied one restored
//	rolling_back   a rollback that didn't finish, all files applied: all restored
//	committed      the decision was made: the directory is only retired
//
// All the copies in one run belong to the same stack, so the first one restores
// and later ones find the stack already restored (a restore path with nothing
// left to undo); leftovers=1 is the cost of one real restore. The stack is
// reset before each scan, and its content afterwards is checked against the
// path the case means to take. The 0 leftover cases are the scan's fixed cost.
func BenchmarkTxnRecovery(b *testing.B) {
	one := txnBenchCases[0]
	for _, mode := range benchSyncModes {
		benchRun(b, mode.name == "off", fmt.Sprintf("sync=%s/leftovers=0/no_dir", mode.name), func(b *testing.B) {
			r := newTxnBenchRig(b, one, mode.set)
			b.ReportAllocs()
			for b.Loop() {
				r.cm.RecoverComposeTxns()
			}
			if r.cm.scanIncomplete() {
				b.Fatal("the scan did not finish")
			}
		})
		benchRun(b, false, fmt.Sprintf("sync=%s/leftovers=0/empty_dir", mode.name), func(b *testing.B) {
			r := newTxnBenchRig(b, one, mode.set)
			if err := os.MkdirAll(r.cm.txnDir, 0o700); err != nil {
				b.Fatal(err)
			}
			b.ReportAllocs()
			for b.Loop() {
				r.cm.RecoverComposeTxns()
			}
			if r.cm.scanIncomplete() {
				b.Fatal("the scan did not finish")
			}
		})
		for _, c := range txnRecoveryCases {
			for _, files := range c.files {
				for _, n := range []int{1, 50, 500} {
					// The committed case has no files=20 variant.
					quick := mode.name == "off" && n == 1 && files == 20
					benchRun(b, quick, fmt.Sprintf("sync=%s/leftovers=%d/%s/files=%d", mode.name, n, c.name, files), func(b *testing.B) {
						r := newTxnBenchRig(b, txnBenchCase{name: "recovery", n: files}, mode.set)
						template := txnLeftover(b, r)
						b.ReportAllocs()
						for b.Loop() {
							b.StopTimer()
							txnSetStack(b, r, c.before)
							txnCloneLeftovers(b, r, template, n, c.state)
							r.start(b)
							r.cm.RecoverComposeTxns()
							r.stop(b)
							if left, _ := os.ReadDir(r.cm.txnDir); len(left) != 0 {
								b.Fatalf("%d entries left in the transaction directory", len(left))
							}
							txnCheckStack(b, r, c.after)
							b.StartTimer()
						}
						r.report(b)
					})
				}
			}
		}
	}
}

// BenchmarkScratchSweep is the startup sweep of the Compose scratch root with 0,
// 50 and 500 operation directories: stale ones it removes, and fresh ones it
// keeps (what every restart finds when a build is still running).
func BenchmarkScratchSweep(b *testing.B) {
	benchQuietLog(b)
	oldBase := composeTmpBase
	base, err := filepath.EvalSymlinks(b.TempDir())
	if err != nil {
		b.Fatal(err)
	}
	composeTmpBase = func() string { return base }
	b.Cleanup(func() { composeTmpBase = oldBase })

	// makeOps creates n operation directories shaped like a real one: the
	// Docker config with a config.json and the owner record of a dead group.
	makeOps := func(b *testing.B, n int, age time.Duration) {
		b.Helper()
		root, err := ensureScratchRoot()
		if err != nil {
			b.Fatal(err)
		}
		when := time.Now().Add(-age)
		for i := range n {
			dir := filepath.Join(root, fmt.Sprintf("%s%06d", composeOpPrefix, i))
			if err := os.MkdirAll(filepath.Join(dir, "docker-config"), 0o700); err != nil {
				b.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, "docker-config", "config.json"), []byte("{}"), 0o600); err != nil {
				b.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, composeOwnerFile), []byte(`{"pgid":999999,"leaderStart":0}`), 0o600); err != nil {
				b.Fatal(err)
			}
			if err := os.Chtimes(dir, when, when); err != nil {
				b.Fatal(err)
			}
		}
	}
	wipe := func(b *testing.B) {
		b.Helper()
		root := filepath.Join(base, composeScratchDir)
		if err := os.RemoveAll(root); err != nil {
			b.Fatal(err)
		}
	}

	benchRun(b, false, "leftovers=0/no_root", func(b *testing.B) {
		root := filepath.Join(base, composeScratchDir)
		wipe(b)
		b.ReportAllocs()
		for b.Loop() {
			if got := sweepComposeTmpDirs(time.Now()); got != 0 {
				b.Fatalf("removed %d with no scratch root", got)
			}
		}
		if _, err := os.Lstat(root); !errors.Is(err, fs.ErrNotExist) {
			b.Fatalf("the scratch root exists: %v", err)
		}
	})
	for _, n := range []int{0, 50, 500} {
		benchRun(b, n == 50, fmt.Sprintf("leftovers=%d/stale", n), func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				b.StopTimer()
				wipe(b)
				makeOps(b, n, 2*composeTmpMaxAge)
				b.StartTimer()
				if got := sweepComposeTmpDirs(time.Now()); got != n {
					b.Fatalf("removed %d, want %d", got, n)
				}
			}
		})
		benchRun(b, n == 50, fmt.Sprintf("leftovers=%d/fresh", n), func(b *testing.B) {
			wipe(b)
			makeOps(b, n, 0)
			b.ReportAllocs()
			for b.Loop() {
				if got := sweepComposeTmpDirs(time.Now()); got != 0 {
					b.Fatalf("removed %d fresh dirs", got)
				}
			}
			b.StopTimer()
			// Removing nothing also describes a sweep that gave up on the root:
			// aged past the limit, the same directories have to go.
			if got := sweepComposeTmpDirs(time.Now().Add(2 * composeTmpMaxAge)); got != n {
				b.Fatalf("removed %d aged dirs, want %d", got, n)
			}
		})
	}
	wipe(b)
}

// BenchmarkComposeStackExecuteStateDir is BenchmarkComposeStackExecute with
// STATE_DIR set, which is how an agent runs when it has crash recovery:
// journals and backups go under <state>/compose-txn, which makes the operation
// directory durable (see makeOpDir), instead of into a temporary directory.
func BenchmarkComposeStackExecuteStateDir(b *testing.B) {
	benchQuietLog(b)
	for _, mode := range benchSyncModes {
		for _, n := range []int{1, 20} {
			quick := mode.name == "off" && n == 20
			benchRun(b, quick, fmt.Sprintf("sync=%s/files=%d", mode.name, n), func(b *testing.B) {
				mode.set(b)
				cm := &ComposeManager{stacksDir: benchStacksDir(b, n), composeBin: benchFakeCompose(b)}
				cm.WithTxnDir(b.TempDir())
				req := ComposeRequest{StackName: "app", Operation: "up", Files: benchStackFiles(n)}
				fsyncs := benchCountFsyncs(b)
				b.ReportAllocs()
				for b.Loop() {
					resp, err := cm.Execute(b.Context(), req)
					if err != nil || !resp.Success {
						b.Fatalf("Execute = %+v, %v", resp, err)
					}
				}
				benchReportFsyncs(b, fsyncs)
				if left, err := os.ReadDir(cm.txnDir); err != nil || len(left) != 0 {
					b.Fatalf("transaction directory: %d entries, %v", len(left), err)
				}
			})
		}
	}
}
