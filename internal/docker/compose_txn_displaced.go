// SPDX-License-Identifier: MIT

package docker

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	applog "github.com/codeswhat/portwing/internal/log"
	"golang.org/x/sys/unix"
)

// A restore or rollback never destroys a live stack entry by name. It checks
// what the file holds (planRecovery, or nothing at all in a live rollback) and
// replaces or removes it later, and a workload that saves the file in between
// would lose that save. So the entry is renamed aside, in its own directory, to
// .portwing-displaced-<operation>-<n>, the restored content is put in its place
// (or the name is left absent), and only then is the displaced entry compared
// with the states the journal knows for the file: unchanged and it is removed,
// changed, unreadable or not a regular file and it stays, with a warning that
// names it, so the operator can recover the save.
//
// The name is a function of the operation directory's name and the index of
// the change in the journal, both on disk before any rename, so recovery finds
// what a crash left by the name alone and no journal rewrite is needed per
// file. n is the change's index plus displacedStride for every copy of the
// name that was already taken.
const (
	displacedPrefix = ".portwing-displaced-"
	displacedStride = 1 << 16
	// displacedSlots is how many copies of one change's name a restore will
	// make, and displacedTries how many times it tries to put the restored file
	// in place before it gives up and leaves the journal for another attempt.
	displacedSlots = 64
	displacedTries = 4
)

// txnBeforeDisplace is called with a stack file's path just before a restore or
// rollback replaces or removes it, the point where a write by the workload used
// to be lost. A variable so tests can make that write.
var txnBeforeDisplace = func(rel string) {}

// txnLinkat is link(2) below a directory descriptor, a variable so tests can
// fail it the way a filesystem without hard links does.
var txnLinkat = unix.Linkat

// txnPutBackRename puts a displaced entry back where a link can't. It has no
// check-then-rename fallback: where the filesystem has no rename that refuses a
// taken name, the entry stays aside and the journal stays pending. A variable
// so tests can make that happen.
var txnPutBackRename = func(fd int, from, to string) error {
	return renameExclusive(fd, from, fd, to)
}

// errDisplacedStranded marks a failed restore that left the file's displaced
// entry beside an absent name: neither the restored file nor the put-back could
// take the name. The restore temp file then stays, because recovery uses it as
// the evidence that the restored file was never put in place (see
// restoreStranded).
var errDisplacedStranded = errors.New("the displaced entry could not be put back")

// asideInRange reports whether n is a name this operation's undo could have
// made: the index of a change the journal backed up, in one of the
// displacedSlots slots aside() tries. A workload that can write its stack
// directory reads the operation id from the first aside and can plant any
// other number, so a name outside this set is not the agent's: settle and
// recovery leave it where it is, like any unrelated file.
func (d *displacer) asideInRange(n int) bool {
	return n/displacedStride < displacedSlots && n%displacedStride < d.j.Backed
}

func displacedName(opID string, n int) string {
	return displacedPrefix + opID + "-" + strconv.Itoa(n)
}

// parseDisplaced returns the number in a displaced name of this operation.
func parseDisplaced(opID, name string) (int, bool) {
	digits, ok := strings.CutPrefix(name, displacedPrefix+opID+"-")
	if !ok || digits == "" || len(digits) > 9 {
		return 0, false
	}
	for _, r := range digits {
		if r < '0' || r > '9' {
			return 0, false
		}
	}
	n, err := strconv.Atoi(digits)
	return n, err == nil
}

// changeStates are the two states a changed file can be in during a
// transaction, the original and then what the change wrote, with the length of
// each when the journal records it. A transaction changes a file once: its plan
// is one request's distinct paths, and validate refuses a journal that lists a
// file twice.
type changeStates struct {
	states []fileState
	sizes  []*int64
}

// plausible reports whether size is the length of one of the present states.
func (cs changeStates) plausible(size int64) bool {
	for k, st := range cs.states {
		if st.present && (cs.sizes[k] == nil || *cs.sizes[k] == size) {
			return true
		}
	}
	return false
}

// buildChangeStates reads the states of the file change i of the journal
// changes.
func buildChangeStates(opDir string, j *txnJournal, i int) (changeStates, error) {
	c := j.Changes[i]
	var original fileState
	var originalSize *int64
	if c.Backup != "" {
		h, err := hashBackup(opDir, c.Backup, c.BackupSize)
		if err != nil {
			return changeStates{}, err
		}
		original = fileState{present: true, sum: h, mode: c.Mode, modeKnown: true}
		originalSize = c.BackupSize
	}
	applied := fileState{present: c.Staged != "", sum: c.Applied}
	if applied.present && c.AppliedMode != nil {
		applied.mode, applied.modeKnown = *c.AppliedMode, true
	}
	return changeStates{
		states: []fileState{original, applied},
		sizes:  []*int64{originalSize, c.AppliedSize},
	}, nil
}

// displacer moves live stack entries aside during one undo and settles them.
type displacer struct {
	pin   *os.File
	opDir string
	opID  string
	j     *txnJournal
	// known are the states by file, from the recovery plan, and read on demand
	// for a live rollback.
	known map[string]changeStates
	// dirs are the directories (below the stack) something was displaced into.
	dirs map[string]bool
	// failed are the changes whose restore or removal failed in this pass. An
	// entry displaced for one of them can be the only copy of the file (the
	// restore took the name away and neither the restored file nor the put-back
	// could take it), so settle keeps it, for the retry to put back.
	failed map[int]bool
	// kept is set when settle moved an entry into the operation directory (see
	// keepAside), or left an unchanged one in place that could not be moved,
	// because its file's name is absent and it is the only copy of the file. The
	// operation directory is then retained too (see undoTxnKeep).
	kept bool
	// retainable is set when the operation directory is kept (it is in the state
	// directory), so a kept entry can be moved into it. See undoTxnKeep.
	retainable bool
	// keptCount and keptBytes are the copies in displaced/ of the operation
	// directory, read from it on first use (an earlier pass may have made some)
	// and added to as copies are made. overBudget counts the entries left in
	// the stack because those totals were full. See keepAside.
	keptCount, keptBytes int64
	keptLoaded           bool
	overBudget           int
}

func newDisplacer(pin *os.File, opDir string, j *txnJournal) *displacer {
	return &displacer{
		pin: pin, opDir: opDir, opID: filepath.Base(opDir), j: j,
		known: map[string]changeStates{}, dirs: map[string]bool{}, failed: map[int]bool{},
	}
}

// statesOf returns the states of rel.
func (d *displacer) statesOf(rel string) (changeStates, error) {
	if cs, ok := d.known[rel]; ok {
		return cs, nil
	}
	i := slices.IndexFunc(d.j.Changes[:d.j.Backed], func(c stackChange) bool { return c.Rel == rel })
	if i < 0 {
		return changeStates{}, errors.New("the journal does not list the file")
	}
	if !d.j.Changes[i].Hashed {
		return changeStates{}, errors.New("the journal records no hash of what the update wrote")
	}
	cs, err := buildChangeStates(d.opDir, d.j, i)
	if err != nil {
		return cs, err
	}
	d.known[rel] = cs
	return cs, nil
}

// aside renames the entry name of dir to the first free displaced name of
// change i and returns that name, "" when there was no such entry.
func (d *displacer) aside(dir dirRef, dirRel string, i int, name string) (string, error) {
	dname := ""
	for k := range displacedSlots {
		cand := displacedName(d.opID, i+k*displacedStride)
		// The rename refuses a taken name itself, so a workload that creates
		// cand after a free check can't have its file replaced.
		err := txnRenameNoReplace(dir.fd, name, dir.fd, cand)
		if errors.Is(err, unix.EEXIST) {
			continue
		}
		if errors.Is(err, unix.ENOENT) {
			return "", nil
		}
		if err != nil {
			return "", err
		}
		dname = cand
		break
	}
	if dname == "" {
		return "", fmt.Errorf("%q has been displaced more than %d times", name, displacedSlots)
	}
	d.dirs[dirRel] = true
	txnStep("displaced", d.opDir)
	return dname, nil
}

// remove takes the change's file away: it is renamed aside, and the name stays
// absent. A file that is already gone is not an error.
func (d *displacer) remove(i int, c stackChange) error {
	dirRel := filepath.Dir(c.Rel)
	parent, err := walkDir(d.pin, dirRel, false)
	if err != nil {
		return err
	}
	defer parent.close()
	txnBeforeDisplace(c.Rel)
	_, err = d.aside(parent, dirRel, i, filepath.Base(c.Rel))
	return err
}

// noHardLinks reports a link(2) error that says the filesystem can't make one,
// as opposed to one that says the name is taken.
func noHardLinks(err error) bool {
	return errors.Is(err, unix.EPERM) || errors.Is(err, unix.EMLINK) || errors.Is(err, unix.ENOSYS) ||
		errors.Is(err, unix.ENOTSUP) || errors.Is(err, unix.EOPNOTSUPP) || errors.Is(err, unix.EXDEV)
}

// place puts the restore temp file rname (in rdir) at tname in tdir, the
// change's file, without replacing an entry that is there: the name is taken
// with a link, which fails when it exists, and whatever holds it is moved aside
// first. A filesystem without hard links gets a rename after the move aside,
// which refuses a name a workload created in between and moves that aside too.
func (d *displacer) place(rdir dirRef, rname string, tdir dirRef, dirRel, tname string, i int) error {
	txnBeforeDisplace(filepath.Join(dirRel, tname))
	linking := true
	last := ""
	fail := func(err error) error {
		if last != "" {
			if uerr := undisplace(tdir, last, tname); uerr != nil {
				return fmt.Errorf("%w (%w): %w", errDisplacedStranded, uerr, err)
			}
		}
		return err
	}
	for range displacedTries {
		if linking {
			err := txnLinkat(rdir.fd, rname, tdir.fd, tname, 0)
			if err == nil {
				// The restore file is now the live one. Its other name goes, and
				// a failure to remove it is the temp file cleanup's to report.
				_ = unix.Unlinkat(rdir.fd, rname, 0)
				return nil
			}
			switch {
			case errors.Is(err, unix.EEXIST):
			case noHardLinks(err):
				linking = false
			default:
				return fail(err)
			}
		}
		dname, err := d.aside(tdir, dirRel, i, tname)
		if err != nil {
			return fail(err)
		}
		if dname != "" {
			last = dname
		}
		if !linking {
			err := txnRenameNoReplace(rdir.fd, rname, tdir.fd, tname)
			if errors.Is(err, unix.EEXIST) {
				// A workload created the name after it was moved aside: the
				// next pass moves that aside too.
				continue
			}
			if err != nil {
				return fail(err)
			}
			return nil
		}
	}
	return fail(fmt.Errorf("%q was replaced again each time it was moved aside", tname))
}

// undisplace puts a displaced entry back under its name when the name is free,
// the state a crash between the move aside and the restore leaves. A name that
// has been taken since leaves the entry where it is, to be settled.
func undisplace(dir dirRef, dname, name string) error {
	err := txnLinkat(dir.fd, dname, dir.fd, name, 0)
	if err == nil {
		// name now holds the inode dname held at the link. Remove dname only if
		// it still does: a workload may have put another entry there since.
		var st unix.Stat_t
		if err := unix.Fstatat(dir.fd, name, &st, unix.AT_SYMLINK_NOFOLLOW); err != nil {
			return err
		}
		swapped, err := unlinkInspectedAt(dir.fd, dname, dname, fileIDOf(&st), false)
		if swapped {
			slog.Warn("a displaced compose stack file was replaced while it was put back, the new entry was left where it is",
				"displaced", boundLog(dname, logNameBytes))
			return nil
		}
		return err
	}
	if errors.Is(err, unix.EEXIST) {
		return nil
	}
	if !noHardLinks(err) {
		return err
	}
	// A directory or a filesystem without hard links: rename, when the name is
	// still free. The rename refuses a taken name itself.
	if err := txnPutBackRename(dir.fd, dname, name); err != nil && !errors.Is(err, unix.EEXIST) {
		return err
	}
	return nil
}

// changeDirs lists the directories of the journaled files, below the stack.
func (d *displacer) changeDirs() []string {
	seen := map[string]bool{}
	var dirs []string
	for _, c := range d.j.Changes[:d.j.Backed] {
		if dir := filepath.Dir(c.Rel); !seen[dir] {
			seen[dir] = true
			dirs = append(dirs, dir)
		}
	}
	slices.Sort(dirs)
	return dirs
}

// listDisplaced returns the names in dirRel that are displaced entries of this
// operation, and how many names that look like one were left out because the
// undo can't have made them (see asideInRange). A directory that isn't there
// has none.
func (d *displacer) listDisplaced(dirRel string) (names []string, skipped int, err error) {
	ref, err := walkDir(d.pin, dirRel, false)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, 0, nil
	}
	if err != nil {
		return nil, 0, err
	}
	defer ref.close()
	fd, err := unix.Openat(ref.fd, ".", unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, 0, err
	}
	f := os.NewFile(uintptr(fd), dirRel) // #nosec G115 -- a descriptor is not negative here.
	defer func() { _ = f.Close() }()
	return d.readDisplaced(f)
}

// readDisplaced is the read of listDisplaced, over the open directory f.
func (d *displacer) readDisplaced(f *os.File) (names []string, skipped int, err error) {
	for {
		entries, err := f.ReadDir(txnReadBatch)
		for _, e := range entries {
			n, ok := parseDisplaced(d.opID, e.Name())
			switch {
			case !ok:
			case d.asideInRange(n):
				names = append(names, e.Name())
			default:
				skipped++
			}
		}
		if errors.Is(err, io.EOF) {
			return names, skipped, nil
		}
		if err != nil {
			return nil, 0, err
		}
	}
}

// restoreStranded undoes a move aside that a crash cut off before the restored
// file was put in place: the file is absent, and the entry that held its name
// is still beside it. Recovery then classifies the file as it was before the
// move. A file the update removed is meant to be absent, and its displaced
// entry is only settled.
//
// The restored file is linked in and only then is its restore temp file
// unlinked, and a failed restore that left an entry stranded keeps the temp
// file. So an absent temp file means the restored file was put in place and
// the name was emptied afterwards, by the workload: the entry is not put back,
// which would bring back the applied copy the operator or workload deleted.
// What is left is the two system calls between the link and the unlink.
func (d *displacer) restoreStranded() bool {
	op := applog.Sanitize(d.opID)
	ok := true
	for _, dirRel := range d.changeDirs() {
		names, _, err := d.listDisplaced(dirRel)
		if err != nil {
			slog.Error("listing displaced compose stack files failed, the journal stays pending", "op", op, "stack", boundLog(d.j.Own, logNameBytes), "error", boundLog(err.Error(), logSampleBytes))
			return false
		}
		// Of the copies of one file's name, the newest moved the live entry.
		newest := map[int]string{}
		top := map[int]int{}
		for _, name := range names {
			n, _ := parseDisplaced(d.opID, name)
			i := n % displacedStride
			if !d.asideInRange(n) || filepath.Dir(d.j.Changes[i].Rel) != dirRel {
				continue
			}
			if cur, seen := top[i]; !seen || n > cur {
				top[i], newest[i] = n, name
			}
		}
		for i, name := range newest {
			c := d.j.Changes[i]
			if c.Backup == "" {
				continue
			}
			placed, err := d.restoreTempGone(c)
			if err != nil {
				slog.Error("checking a compose restore temp file failed, the journal stays pending", "op", op, "file", boundLog(c.Rel, logNameBytes), "error", boundLog(err.Error(), logSampleBytes))
				ok = false
				continue
			}
			if placed {
				// Settled with the rest: unchanged and it goes, changed and it
				// stays beside the file, named in a warning.
				continue
			}
			if !d.putBack(dirRel, name, filepath.Base(c.Rel)) {
				ok = false
			}
		}
	}
	return ok
}

// restoreTempGone reports whether the change's restore temp file is absent.
func (d *displacer) restoreTempGone(c stackChange) (bool, error) {
	ref, err := walkDir(d.pin, filepath.Dir(c.Restore), false)
	if errors.Is(err, fs.ErrNotExist) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	defer ref.close()
	var st unix.Stat_t
	err = unix.Fstatat(ref.fd, filepath.Base(c.Restore), &st, unix.AT_SYMLINK_NOFOLLOW)
	if errors.Is(err, unix.ENOENT) {
		return true, nil
	}
	return false, err
}

// putBack moves a displaced entry back to name when name is absent.
func (d *displacer) putBack(dirRel, dname, name string) bool {
	ref, err := walkDir(d.pin, dirRel, false)
	if err != nil {
		slog.Error("reaching a displaced compose stack file failed, the journal stays pending", "op", applog.Sanitize(d.opID), "file", boundLog(filepath.Join(dirRel, name), logNameBytes), "error", boundLog(err.Error(), logSampleBytes))
		return false
	}
	defer ref.close()
	var st unix.Stat_t
	err = unix.Fstatat(ref.fd, name, &st, unix.AT_SYMLINK_NOFOLLOW)
	if err == nil {
		return true
	}
	if !errors.Is(err, unix.ENOENT) {
		slog.Error("checking a compose stack file failed, the journal stays pending", "op", applog.Sanitize(d.opID), "file", boundLog(filepath.Join(dirRel, name), logNameBytes), "error", boundLog(err.Error(), logSampleBytes))
		return false
	}
	if err := undisplace(ref, dname, name); err != nil {
		slog.Error("putting a displaced compose stack file back failed, the journal stays pending: if this repeats, move the displaced file to its file name by hand",
			"op", applog.Sanitize(d.opID), "stack", boundLog(d.j.Own, logNameBytes), "file", boundLog(filepath.Join(dirRel, name), logNameBytes), "displaced", boundLog(filepath.Join(dirRel, dname), logNameBytes), "error", boundLog(err.Error(), logSampleBytes))
		return false
	}
	return true
}

// settle compares every displaced entry of this operation, in the directories
// the undo displaced into and, for recovery, all those the journal's files are
// in, since a crash may have left one. It reports false when an entry that is
// unchanged could not be removed or a directory could not be listed.
func (d *displacer) settle(all bool) bool {
	dirs := map[string]bool{}
	for dir := range d.dirs {
		dirs[dir] = true
	}
	if all {
		for _, dir := range d.changeDirs() {
			dirs[dir] = true
		}
	}
	sorted := make([]string, 0, len(dirs))
	for dir := range dirs {
		sorted = append(sorted, dir)
	}
	slices.Sort(sorted)
	ok := true
	skipped := 0
	for _, dirRel := range sorted {
		names, skip, err := d.listDisplaced(dirRel)
		skipped += skip
		if err != nil {
			slog.Error("listing displaced compose stack files failed, the journal stays pending", "stack", boundLog(d.j.Own, logNameBytes), "error", boundLog(err.Error(), logSampleBytes))
			ok = false
			continue
		}
		slices.Sort(names)
		for _, name := range names {
			if !d.settleOne(dirRel, name) {
				ok = false
			}
		}
	}
	if skipped > 0 {
		slog.Warn("names that look like this update's displaced compose stack files were left where they are, they were not made by the undo",
			"stack", boundLog(d.j.Own, logNameBytes), "skipped", skipped)
	}
	if d.overBudget > 0 {
		slog.Warn("displaced compose stack files past the per-operation bound on kept copies stay beside the restored files",
			"stack", boundLog(d.j.Own, logNameBytes), "over_budget", d.overBudget, "max_copies", txnMaxKeptCopies, "max_bytes", txnMaxKeptBytes)
	}
	// Copies an earlier pass made also keep the operation directory: a crash
	// after the last aside left the stack and before the directory was retained
	// must not end with the directory retired.
	has, err := d.hasKeptCopies()
	if err != nil {
		slog.Error("looking for kept displaced compose stack files failed, the journal stays pending", "stack", boundLog(d.j.Own, logNameBytes), "error", boundLog(err.Error(), logSampleBytes))
		return false
	}
	d.kept = d.kept || has
	return ok
}

// settleOne removes a displaced entry that still holds one of the states the
// journal knows for its file, and keeps and reports any other. An entry of a
// change whose restore failed in this pass stays whatever it holds: the file
// may be missing, and the next recovery puts the entry back (restoreStranded).
func (d *displacer) settleOne(dirRel, name string) bool {
	n, _ := parseDisplaced(d.opID, name)
	i := n % displacedStride
	if !d.asideInRange(n) || filepath.Dir(d.j.Changes[i].Rel) != dirRel {
		return true
	}
	if d.failed[i] {
		return true
	}
	rel := d.j.Changes[i].Rel
	dispRel := filepath.Join(dirRel, name)
	unchanged, id, err := d.unchanged(rel, dispRel)
	if unchanged {
		// An entry is only a duplicate when the file it displaced is back under
		// its name. With the name absent and a file the undo meant to restore,
		// it can be the only applied copy: the restore temp file the recovery
		// reads as "put in place" may have been removed by the workload, or the
		// restored file deleted after it was linked. It stays, with its
		// operation directory.
		if d.j.Changes[i].Backup != "" {
			live, lerr := d.liveName(dirRel, filepath.Base(rel))
			if lerr != nil {
				slog.Error("checking a compose stack file before removing its displaced copy failed, the journal stays pending", "file", boundLog(rel, logNameBytes), "error", boundLog(lerr.Error(), logSampleBytes))
				return false
			}
			if !live {
				return d.keepOrStay(dispRel, rel, n, "a compose stack file is absent after the update was undone, its displaced copy was kept in the retained operation directory",
					"a compose stack file is absent after the update was undone, its displaced copy was kept in its place", "", true)
			}
		}
		swapped, err := unlinkInspected(d.pin, dispRel, id)
		if swapped {
			slog.Warn("a displaced compose stack file was replaced after it was checked, the new entry was left beside the restored file",
				"stack", boundLog(d.j.Own, logNameBytes), "displaced", boundLog(dispRel, logNameBytes))
			return true
		}
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			slog.Error("removing a displaced compose stack file failed", "file", boundLog(dispRel, logNameBytes), "error", boundLog(err.Error(), logSampleBytes))
			return false
		}
		return true
	}
	why := "its content is not one the update knew"
	if err != nil {
		why = "it could not be compared: " + err.Error()
	}
	return d.keepOrStay(dispRel, rel, n, "a compose stack file was changed while the update was being undone, the changed copy was kept in the retained operation directory",
		"a compose stack file was changed while the update was being undone, the changed copy was kept beside the restored file", why, false)
}

// keepOrStay keeps a displaced entry: its bytes go into the operation
// directory, which is then retained, and the entry leaves the stack (see
// keepAside). An entry that can't be copied by nature (not a regular file, or
// longer than a backup may be) stays beside the restored file, with a warning
// naming it. A copy that fails leaves the entry where it is and the journal
// pending, so the bytes are never dropped. msg is the warning for an entry that
// was moved and stayMsg the one for an entry left where it was because the
// operation directory can't hold it (no state directory). why, when set, is why the entry
// wasn't taken for an unchanged one. onlyCopy is set when the entry can be the
// only copy of its file, which keeps the operation directory even when the
// entry could not be moved.
func (d *displacer) keepOrStay(dispRel, rel string, n int, msg, stayMsg, why string, onlyCopy bool) bool {
	args := []any{"stack", boundLog(d.j.Own, logNameBytes), "file", boundLog(rel, logNameBytes)}
	if why != "" {
		args = append(args, "reason", boundLog(why, logNameBytes))
	}
	if !d.retainable {
		slog.Warn(stayMsg,
			append(args, "displaced", boundLog(dispRel, logNameBytes))...)
		d.kept = d.kept || onlyCopy
		return true
	}
	res, slot, err := d.keepAside(dispRel, rel, n)
	if err != nil {
		slog.Error("a displaced compose stack file could not be moved out of the stack directory, it stays beside the restored file and the journal stays pending",
			append(args, "displaced", boundLog(dispRel, logNameBytes), "error", boundLog(err.Error(), logSampleBytes))...)
		return false
	}
	switch res {
	case keepMoved:
		d.kept = true
		slog.Warn(msg, append(args, "retained", boundLog(d.retainedCopyPath(slot), logNameBytes))...)
	case keepSwapped:
		// The copy is in the operation directory and the new entry was left.
		d.kept = true
		slog.Warn("a displaced compose stack file was replaced after its copy was made, the copy was kept in the retained operation directory and the new entry was left beside the restored file",
			append(args, "displaced", boundLog(dispRel, logNameBytes), "retained", boundLog(d.retainedCopyPath(slot), logNameBytes))...)
	case keepOverBudget:
		// Counted, and logged once for the settle.
		d.overBudget++
		d.kept = d.kept || onlyCopy
	case keepUnreadable:
		// It can be the only copy of what was saved, so the backups stay as
		// well, and the stack is not held over a file nothing here can read.
		slog.Warn("a displaced compose stack file could not be opened by the agent, so it was left where it is: read it as its owner, move what you need over the restored file, then delete it",
			append(args, "displaced", boundLog(dispRel, logNameBytes))...)
		d.kept = true
	case keepStays:
		// Nothing was copied, so this entry doesn't need the operation
		// directory, and the stack file that matters is the one it displaced.
		slog.Warn("a displaced compose stack file is not a regular file this size or smaller, so it could not be copied out of the stack directory and stays beside the restored file",
			append(args, "displaced", boundLog(dispRel, logNameBytes))...)
		d.kept = d.kept || onlyCopy
	}
	return true
}

// liveName reports whether name exists in dirRel, below the stack.
func (d *displacer) liveName(dirRel, name string) (bool, error) {
	ref, err := walkDir(d.pin, dirRel, false)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	defer ref.close()
	var st unix.Stat_t
	err = unix.Fstatat(ref.fd, name, &st, unix.AT_SYMLINK_NOFOLLOW)
	if errors.Is(err, unix.ENOENT) {
		return false, nil
	}
	return err == nil, err
}

// unchanged reports whether the displaced entry holds one of the states of rel.
// It also returns the identity of the file it read, for removing it only if
// the name still refers to it.
func (d *displacer) unchanged(rel, dispRel string) (bool, fileID, error) {
	cs, err := d.statesOf(rel)
	if err != nil {
		return false, fileID{}, err
	}
	cur, id, err := inspectPinnedFileID(d.pin, dispRel, cs.plausible)
	if err != nil {
		return false, fileID{}, err
	}
	return position(cs.states, cur) >= 0, id, nil
}
