// SPDX-License-Identifier: MIT

package docker

import (
	"bytes"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"maps"
	"math/rand/v2"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// A crash simulator for the compose transaction. An update of a small stack is
// undone in one of five ways (the scenes), and faults are injected at the
// points where the transaction touches the disk: the process dies, a call fails
// with an I/O error, or a user saves one of the stack's files. A stat or a read
// of an opened file is a point, and so is the write of a kept copy, which is
// half done there: a fault leaves it torn. Recovery then runs until nothing is
// injected any more, and these hold:
//
//  1. No save is lost: its content is still in the stack or the state directory.
//  2. No old content goes over a newer save. A save made between a crash and the
//     next recovery stays where it is. One a running restore replaces is kept,
//     and a log line names the file, or the record beside the kept copy does (a
//     process that dies between the two has no line to write).
//  3. The stack is all old or all new. With a save, the other files may be a mix
//     only if a log line says nothing was restored.
//  4. A refused or half-applied update is never left installed.
//  5. The stack is not held, nothing is retained unless there is a save or a
//     call failed (a file that can't be compared is kept), and no temp or
//     displaced file is left in the stack.
//  6. Another recovery changes nothing.
//
// Every single fault runs. Pairs of faults are sampled with a fixed seed. It
// takes two faults to kill or fail a kept copy, which a sample seldom hits, so
// some such pairs always run (see simKeptPoint).
// PORTWING_CRASH_SIM=full runs all of them, and =off skips the test, which the
// mutation run does: it repeats the package's tests for every mutant.

const simSave = "user save!\n"

var (
	simOld = map[string]string{"compose.yaml": "old compose\n", "conf/keep.txt": "old keep\n", ".env.drydock": "OLD=1\n", "z/last.txt": "old last\n"}
	simNew = map[string]string{"compose.yaml": "new compose\n", "conf/keep.txt": "new keep\n", "a/b/c.conf": "created\n", "z/last.txt": "new last\n"}
	// simSaved are the files a user saves: the first, a middle one and the last
	// the update writes.
	simSaved = []string{"compose.yaml", "conf/keep.txt", "z/last.txt"}
)

type simScene int

const (
	// simRollback is Execute rolling back an update it has just applied.
	simRollback simScene = iota
	// simNoMarker is the same when the rolling_back record can't be written.
	simNoMarker
	// simHalfApplied is recovery after a crash between two of the renames.
	simHalfApplied
	// simRefused is recovery of an applied update the input guard refuses.
	simRefused
	// simHalfAppliedV110 is simHalfApplied from a journal as v1.10.0 wrote it,
	// with no ordered field.
	simHalfAppliedV110
	simScenes
)

func (s simScene) String() string {
	return [...]string{"rollback", "rollback without its marker", "half applied", "refused", "half applied from v1.10.0"}[s]
}

type simKind int

const (
	simCrash simKind = iota
	simError
	// simUserReplaces and simUserWrites are a save by rename and by opening the
	// name.
	simUserReplaces
	simUserWrites
)

// simFault is one fault at the at'th point of a phase. Phase 0 is the undo the
// scene is about and phase 1 the recovery after it. At point 0 a save lands
// before the phase starts.
type simFault struct {
	kind  simKind
	phase int
	at    int
	rel   string
}

func (f simFault) isSave() bool { return f.kind == simUserReplaces || f.kind == simUserWrites }

func (f simFault) String() string {
	what := [...]string{"crash", "error", "save by rename of", "save by write of"}[f.kind]
	return fmt.Sprintf("%s %s at %d.%d", what, f.rel, f.phase, f.at)
}

type simCase struct {
	scene simScene
	// noLink is a filesystem without hard links.
	noLink bool
	faults []simFault
}

type simDied struct{}

// simRun is the state of the case being run. The hooks read it.
type simRun struct {
	c     simCase
	app   string
	phase int
	armed bool
	at    int
	// points and errable record what each phase reached: how many points, and
	// which of them can fail.
	points  [2]int
	errable [2][]int
	saved   string
	// names says what each point of each phase was, for a failure report.
	names [2][]string
}

// point is called by every hook. It injects the faults due here and returns the
// error the call should fail with.
func (r *simRun) point(canFail bool, name string) error {
	if !r.armed {
		return nil
	}
	r.names[r.phase] = append(r.names[r.phase], name)
	r.at++
	r.points[r.phase] = r.at
	if canFail {
		r.errable[r.phase] = append(r.errable[r.phase], r.at)
	}
	var err error
	for _, f := range r.c.faults {
		if f.phase != r.phase || f.at != r.at {
			continue
		}
		switch {
		case f.isSave():
			r.save(f)
		case f.kind == simCrash:
			panic(simDied{})
		case canFail:
			err = unix.EIO
		}
	}
	return err
}

func (r *simRun) save(f simFault) {
	path := filepath.Join(r.app, f.rel)
	r.saved = f.rel
	// A save into a directory the undo has removed fails, as the user's would.
	if f.kind == simUserReplaces {
		if os.WriteFile(path+".usr", []byte(simSave), 0o600) == nil {
			_ = os.Rename(path+".usr", path)
			return
		}
	} else if os.WriteFile(path, []byte(simSave), 0o600) == nil {
		return
	}
	r.saved = ""
}

// simKeptWriter writes a kept copy in two halves with a point between them.
type simKeptWriter struct {
	f   *os.File
	run **simRun
}

func (w simKeptWriter) Write(p []byte) (int, error) {
	n, err := w.f.Write(p[:len(p)/2])
	if err != nil {
		return n, err
	}
	if err := (*w.run).point(true, simKeptWrite); err != nil {
		return n, err
	}
	m, err := w.f.Write(p[n:])
	return n + m, err
}

// simReader makes the first read of a stack file a point that can fail.
type simReader struct {
	f    *os.File
	run  **simRun
	read bool
}

func (s *simReader) Read(p []byte) (int, error) {
	if !s.read {
		s.read = true
		if err := (*s.run).point(true, "read "+filepath.Base(s.f.Name())); err != nil {
			return 0, err
		}
	}
	return s.f.Read(p)
}

// simInstall puts the hooks in for one test. Syncs are only points: nothing
// here reads what a power loss would keep.
func simInstall(t *testing.T, run **simRun) {
	t.Helper()
	fsync, rename, step, link, noReplace, putBack := txnFsync, txnRename, txnStep, txnLinkat, txnRenameNoReplace, txnPutBackRename
	unlink, open, beforeUnlink, beforeDisplace, guard, logger := txnUnlinkat, txnOpenPinned, txnBeforeUnlinkInspected, txnBeforeDisplace, recoveryGuard, slog.Default()
	keepWriter, fstat, hashRead := txnKeepWriter, txnFstat, txnHashRead
	t.Cleanup(func() {
		txnFsync, txnRename, txnStep, txnLinkat, txnRenameNoReplace, txnPutBackRename = fsync, rename, step, link, noReplace, putBack
		txnUnlinkat, txnOpenPinned, txnBeforeUnlinkInspected, txnBeforeDisplace, recoveryGuard = unlink, open, beforeUnlink, beforeDisplace, guard
		txnKeepWriter, txnFstat, txnHashRead = keepWriter, fstat, hashRead
		slog.SetDefault(logger)
	})
	// call runs a call between two points, the first of which can fail it.
	call := func(name string, do func() error) error {
		if err := (*run).point(true, name); err != nil {
			return err
		}
		err := do()
		_ = (*run).point(false, "after "+name)
		return err
	}
	txnFsync = func(f *os.File) error { return (*run).point(true, "sync "+filepath.Base(f.Name())) }
	txnRename = func(from, to string) error {
		if (*run).c.scene == simNoMarker && (*run).armed && (*run).phase == 0 && filepath.Base(to) == txnJournalName {
			if data, err := os.ReadFile(from); err == nil && bytes.Contains(data, []byte(`"state":"`+txnRollingBack+`"`)) {
				return unix.EIO
			}
		}
		return call("rename "+filepath.Base(to), func() error { return os.Rename(from, to) })
	}
	txnStep = func(name, _ string) { _ = (*run).point(false, "step "+name) }
	txnLinkat = func(od int, op string, nd int, np string, flags int) error {
		if (*run).c.noLink {
			return unix.EPERM
		}
		return call("link "+np, func() error { return link(od, op, nd, np, flags) })
	}
	txnRenameNoReplace = func(od int, op string, nd int, np string) error {
		return call("move "+op, func() error { return noReplace(od, op, nd, np) })
	}
	txnPutBackRename = func(fd int, from, to string) error {
		return call("put back "+to, func() error { return putBack(fd, from, to) })
	}
	txnUnlinkat = func(fd int, name string, flags int) error {
		return call("unlink "+name, func() error { return unlink(fd, name, flags) })
	}
	txnOpenPinned = func(pin *os.File, rel string) (*os.File, error) {
		if err := (*run).point(true, "open "+rel); err != nil {
			return nil, err
		}
		return open(pin, rel)
	}
	txnKeepWriter = func(f *os.File) io.Writer { return simKeptWriter{f: f, run: run} }
	txnFstat = func(f *os.File) (fs.FileInfo, error) {
		if err := (*run).point(true, "fstat "+filepath.Base(f.Name())); err != nil {
			return nil, err
		}
		return fstat(f)
	}
	txnHashRead = func(f *os.File) io.Reader { return &simReader{f: f, run: run} }
	txnBeforeUnlinkInspected = func(rel string) { _ = (*run).point(false, "before unlinking "+rel) }
	txnBeforeDisplace = func(rel string) { _ = (*run).point(false, "before displacing "+rel) }
	recoveryGuard = func(*ComposeManager, string, *os.File) error {
		if (*run).c.scene == simRefused {
			return refuse("simulated")
		}
		return nil
	}
}

// dies runs f and swallows a simulated death.
func dies(f func()) {
	defer func() {
		if p := recover(); p != nil {
			if _, ok := p.(simDied); !ok {
				panic(p)
			}
		}
	}()
	f()
}

// simFiles reads the files under dir, keyed by their path below it.
func simFiles(t *testing.T, dir string) map[string]string {
	t.Helper()
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = root.Close() }()
	files := map[string]string{}
	err = fs.WalkDir(root.FS(), ".", func(path string, d fs.DirEntry, err error) error {
		if err != nil || !d.Type().IsRegular() {
			return err
		}
		data, err := fs.ReadFile(root.FS(), path)
		files[path] = string(data)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return files
}

// simEntries counts what a directory of the state directory holds.
func simEntries(state, dir string) int {
	entries, _ := os.ReadDir(filepath.Join(state, dir))
	return len(entries)
}

// simRecorded reports whether the record beside a kept copy names rel.
func simRecorded(files map[string]string, rel string) bool {
	for name, data := range files {
		if strings.Contains(name, "/"+txnDisplacedKeepDir+"/") && strings.Contains(data, `"rel":"`+rel+`"`) {
			return true
		}
	}
	return false
}

type simResult struct {
	points  [2]int
	errable [2][]int
	names   [2][]string
	broken  []string
	log     string
}

func simulate(t *testing.T, base string, run **simRun, c simCase) simResult {
	t.Helper()
	world, err := os.MkdirTemp(base, "w")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.RemoveAll(world) }()
	stacks, state := filepath.Join(world, "stacks"), filepath.Join(world, "state")
	app := filepath.Join(stacks, "app")
	for rel, data := range simOld {
		covWrite(t, filepath.Join(app, rel), data)
	}
	var log bytes.Buffer
	slog.SetDefault(slog.New(slog.NewTextHandler(&log, nil)))
	r := &simRun{c: c, app: app}
	*run = r

	manager := func() *ComposeManager { return (&ComposeManager{stacksDir: stacks}).WithTxnDir(state) }
	cm := manager()
	var txn stackTxn
	update := func() {
		req := ComposeRequest{StackName: "app", Files: simNew, ClearEnvFile: true}
		if err := cm.updateStackTxn(req, &txn); err != nil {
			t.Fatal(err)
		}
	}
	if c.scene == simHalfApplied || c.scene == simHalfAppliedV110 {
		applied, step := 0, txnStep
		txnStep = func(name, _ string) {
			if name == "applied" {
				if applied++; applied == 3 {
					panic(simDied{})
				}
			}
		}
		dies(update)
		txnStep = step
	} else {
		update()
	}
	live := c.scene == simRollback || c.scene == simNoMarker
	if !live {
		abandonTxn(&txn)
	}
	if c.scene == simHalfAppliedV110 {
		stripOrdered(t, state)
		if _, j := readTxnJournal(t, state); j.Ordered {
			t.Fatal("the journal is still marked ordered")
		}
	}

	// betweenSave is a save a recovery finds already made.
	betweenSave := ""
	for phase := range 2 {
		r.phase, r.at = phase, 0
		for _, f := range c.faults {
			if f.phase == phase && f.at == 0 && f.isSave() {
				r.save(f)
				if (phase == 1 || !live) && r.saved != "" {
					betweenSave = f.rel
				}
			}
		}
		r.armed = true
		if phase == 0 && live {
			dies(txn.rollback)
			if txn.root != nil {
				abandonTxn(&txn)
			}
		} else {
			dies(func() { manager() })
		}
		r.armed = false
	}
	r.c.faults = nil
	// With no operation directory and nothing retained there is nothing another
	// recovery could act on, which saves most of the run.
	var last *ComposeManager
	var settled map[string]string
	converge := simEntries(state, composeTxnDirName)+simEntries(state, txnRetainedDirName) > 0
	if converge {
		manager()
		last = manager()
		settled = simFiles(t, world)
		manager()
	}

	res := simResult{points: r.points, errable: r.errable, names: r.names, log: log.String()}
	broken := func(format string, args ...any) { res.broken = append(res.broken, fmt.Sprintf(format, args...)) }
	got := simFiles(t, app)
	for name := range got {
		if strings.HasPrefix(filepath.Base(name), txnTempPrefix) {
			broken("%s was left in the stack", name)
		}
	}
	if converge {
		if again := simFiles(t, world); !maps.Equal(settled, again) {
			broken("another recovery changed %v to %v", settled, again)
		}
		if err := last.checkTxnPending(pwKey(t, last, "app")); err != nil {
			broken("the stack is held: %v", err)
		}
	}
	saved := r.saved
	if saved != "" {
		if settled == nil {
			settled = simFiles(t, world)
		}
		if !slices.Contains(slices.Collect(maps.Values(settled)), simSave) {
			broken("the save of %s is lost", saved)
		}
		if got[saved] != simSave {
			if betweenSave == saved {
				broken("a save of %s made before the recovery was replaced with %q", saved, got[saved])
			}
			if !strings.Contains(res.log, "file="+saved) && !strings.Contains(res.log, "nothing restored") && !simRecorded(settled, saved) {
				broken("the save of %s was replaced and no log line names it", saved)
			}
		}
	} else if !slices.ContainsFunc(c.faults, func(f simFault) bool { return f.kind == simError }) {
		if simEntries(state, txnRetainedDirName) > 0 {
			broken("an operation is retained with no save and no failed call")
		}
	}
	// The saved file is judged above, so it is left out of the comparisons.
	without := func(m map[string]string) map[string]string {
		m = maps.Clone(m)
		delete(m, saved)
		return m
	}
	isOld, isNew := maps.Equal(without(got), without(simOld)), maps.Equal(without(got), without(simNew))
	if !isOld && !isNew && (saved == "" || !strings.Contains(res.log, "nothing restored")) {
		broken("the stack is mixed: %q", got)
	}
	halfApplied := c.scene == simHalfApplied || c.scene == simHalfAppliedV110
	if saved == "" && isNew && (halfApplied || c.scene == simRefused) {
		broken("the %s update was left installed", c.scene)
	}
	return res
}

// simPairs are the combinations of two faults. probe is what the run with only
// the first of them reached.
func simPairs(first simFault, probe simResult) (pairs [][]simFault) {
	add := func(second simFault) { pairs = append(pairs, []simFault{first, second}) }
	switch {
	case first.kind == simCrash:
		for at := 0; at <= probe.points[1]; at++ {
			if at > 0 {
				add(simFault{kind: simCrash, phase: 1, at: at})
			}
			add(simFault{kind: simUserReplaces, phase: 1, at: at, rel: "conf/keep.txt"})
		}
	case first.kind == simError:
		for at := 1; at <= probe.points[1]; at++ {
			add(simFault{kind: simCrash, phase: 1, at: at})
		}
		for _, at := range probe.errable[1] {
			add(simFault{kind: simError, phase: 1, at: at})
		}
		for at := first.at + 1; at <= probe.points[0]; at++ {
			add(simFault{kind: simCrash, at: at})
		}
	case first.phase == 0:
		for at := max(first.at, 1); at <= probe.points[0]; at++ {
			add(simFault{kind: simCrash, at: at})
		}
		for _, at := range probe.errable[0] {
			if at >= first.at {
				add(simFault{kind: simError, at: at})
			}
		}
	}
	return pairs
}

// simKeptWrite names the point halfway through the write of a kept copy.
const simKeptWrite = "write kept copy"

// simKeptPoint says whether f kills or fails a stat, a read or the write of a
// kept copy, in a run whose points were names. The key is what f does and which
// such point of its phase it hits, without the operation's name. The default
// run runs the first pair of each key.
func simKeptPoint(f simFault, names [2][]string) (string, bool) {
	if f.isSave() || f.at > len(names[f.phase]) {
		return "", false
	}
	kind := func(name string) string {
		for _, prefix := range []string{"fstat ", "read "} {
			if strings.HasPrefix(name, prefix+displacedPrefix) {
				return prefix + "aside"
			}
		}
		if name == simKeptWrite {
			return name
		}
		return ""
	}
	hit := kind(names[f.phase][f.at-1])
	if hit == "" {
		return "", false
	}
	nth := 0
	for _, name := range names[f.phase][:f.at] {
		if kind(name) == hit {
			nth++
		}
	}
	return fmt.Sprintf("%d %s %d in phase %d", f.kind, hit, nth, f.phase), true
}

// simBase is where the stacks and state directories of the cases go: in memory
// where the system has it, since nothing here reads what reaches a disk and the
// run is thousands of small writes.
func simBase(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("/dev/shm", "portwing-sim-")
	if err != nil {
		return t.TempDir()
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return dir
}

// simSample is how many pairs each scene samples by default, on each
// filesystem.
const simSample = 60

// simShare names the environment variable that tells a child process which
// scene and filesystem to sweep.
const simShare = "PORTWING_CRASH_SIM_SCENE"

// The hooks are package variables, so one process runs one case at a time. Each
// scene and filesystem gets a process of its own, which is this test binary
// running this test again, and they run side by side.
func TestComposeTxnCrashSimulator(t *testing.T) {
	mode := os.Getenv("PORTWING_CRASH_SIM")
	if mode == "off" {
		t.Skip("PORTWING_CRASH_SIM=off")
	}
	share := os.Getenv(simShare)
	for scene := range simScenes {
		for _, noLink := range []bool{false, true} {
			name := fmt.Sprintf("%s noLink=%v", scene, noLink)
			switch share {
			case name:
				simSweep(t, scene, noLink, mode == "full")
			case "":
				t.Run(name, func(t *testing.T) {
					t.Parallel()
					args := []string{"-test.run=^TestComposeTxnCrashSimulator$", "-test.v"}
					if deadline, ok := t.Deadline(); ok {
						args = append(args, "-test.timeout="+time.Until(deadline).String())
					}
					child := exec.CommandContext(t.Context(), os.Args[0], args...) // #nosec G204 G702 -- this test binary.
					child.Env = append(os.Environ(), simShare+"="+name)
					out, err := child.CombinedOutput()
					if err != nil {
						t.Fatalf("%v\n%s", err, out)
					}
					for line := range strings.Lines(string(out)) {
						if _, counts, ok := strings.Cut(line, ": "); ok && strings.Contains(counts, "single faults") {
							t.Log(strings.TrimSpace(counts))
						}
					}
				})
			}
		}
	}
}

// simSweep runs one scene's cases on one filesystem.
func simSweep(t *testing.T, scene simScene, noLink, full bool) {
	t.Helper()
	var run *simRun
	simInstall(t, &run)
	base := simBase(t)
	failures, singles := 0, 0
	try := func(faults ...simFault) simResult {
		res := simulate(t, base, &run, simCase{scene: scene, noLink: noLink, faults: faults})
		if len(res.broken) > 0 {
			if failures++; failures <= 3 {
				var where []string
				for _, f := range faults {
					if f.at > 0 && f.at <= len(res.names[f.phase]) {
						where = append(where, res.names[f.phase][f.at-1])
					}
				}
				t.Errorf("faults %v (%s): %s\n%s", faults, strings.Join(where, ", "), strings.Join(res.broken, "; "), res.log)
			}
		}
		return res
	}
	clean := try()
	var pairs, kept [][]simFault
	covered := map[string]bool{}
	single := func(first simFault) {
		singles++
		probe := try(first)
		for _, pair := range simPairs(first, probe) {
			pairs = append(pairs, pair)
			if key, ok := simKeptPoint(pair[1], probe.names); ok && !covered[key] {
				covered[key] = true
				kept = append(kept, pair)
			}
		}
	}
	for at := 0; at <= clean.points[0]; at++ {
		if at > 0 {
			single(simFault{kind: simCrash, at: at})
		}
		for _, rel := range simSaved {
			single(simFault{kind: simUserReplaces, at: at, rel: rel})
			single(simFault{kind: simUserWrites, at: at, rel: rel})
		}
	}
	for _, at := range clean.errable[0] {
		single(simFault{kind: simError, at: at})
	}
	// Every scene keeps a copy, so a missing kind means its name has changed.
	for _, kind := range []string{"fstat aside", "read aside", simKeptWrite} {
		for _, fault := range []simKind{simCrash, simError} {
			prefix := fmt.Sprintf("%d %s ", fault, kind)
			if !slices.ContainsFunc(slices.Collect(maps.Keys(covered)), func(key string) bool { return strings.HasPrefix(key, prefix) }) {
				t.Errorf("no pair of faults hits %q with fault kind %d", kind, fault)
			}
		}
	}
	sample := pairs
	if !full {
		rng := rand.New(rand.NewPCG(1, uint64(scene))) // #nosec G404 -- a fixed sample, not a secret.
		rng.Shuffle(len(sample), func(i, j int) { sample[i], sample[j] = sample[j], sample[i] })
		sample = append(kept, sample[:min(len(sample), simSample)]...)
	}
	for _, faults := range sample {
		try(faults...)
	}
	if failures > 3 {
		t.Errorf("%d cases failed in all", failures)
	}
	t.Logf("%d points, %d single faults, %d of %d pairs", clean.points[0], singles, len(sample), len(pairs))
}
