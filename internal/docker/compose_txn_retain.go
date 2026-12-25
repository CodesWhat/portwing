// SPDX-License-Identifier: MIT

package docker

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	applog "github.com/codeswhat/portwing/internal/log"
)

// The retained directory keeps the operation directories recovery could not
// settle safely. It is shared by every agent on the state directory, so
// retaining and pruning run under a lock file beside it, and a retained
// operation directory carries a marker with the order it was retained in. Only
// a directory with a valid marker is counted, ordered or removed: anything else
// in there is not ours.
const (
	txnRetainedMarkerName = "retained.json"
	txnRetainedMarkerMax  = 4 << 10
	txnRetainedVersion    = 1
	txnRetainedLockSuffix = ".lock"
	// txnPruningPrefix names a retained directory that is being removed.
	txnPruningPrefix = ".prune-"
)

var (
	// txnRetainedLockWait bounds the wait for another process's retention, and
	// txnRetainSyncTries the attempts at syncing the parents of a directory that
	// has already moved. Variables so tests can shorten them.
	txnRetainedLockWait = 10 * time.Second
	txnRetainSyncTries  = 3
)

// retainedMarker is retained.json: when an operation directory was retained and
// its place in the order. seq is one past the highest in the directory at the
// time, read under the lock.
type retainedMarker struct {
	Version int    `json:"version"`
	Seq     uint64 `json:"seq"`
	At      string `json:"at"`
}

// retainedOp is a retained operation directory with a valid marker.
type retainedOp struct {
	name  string
	seq   uint64
	at    time.Time
	bytes int64
}

// lockRetained takes the exclusive lock that serializes retaining and pruning
// across processes, waiting for it a bounded time. The lock file is in the state
// directory, beside the retained directory and not in it.
func lockRetained(retained string) (*os.File, error) {
	return lockRetainedWait(retained, txnRetainedLockWait)
}

// tryLockRetained takes the lock if it is free right now and reports errTxnBusy
// at once if it is not.
func tryLockRetained(retained string) (*os.File, error) {
	return lockRetainedWait(retained, 0)
}

// lockRetainedWait is lockRetained with the wait given: none makes one attempt.
func lockRetainedWait(retained string, wait time.Duration) (*os.File, error) {
	f, err := os.OpenFile(retained+txnRetainedLockSuffix, os.O_RDWR|os.O_CREATE|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0o600) // #nosec G304 -- beside the retained directory in the state directory.
	if err != nil {
		return nil, err
	}
	return lockRetainedFile(f, wait)
}

func lockRetainedFile(f *os.File, wait time.Duration) (*os.File, error) {
	deadline := time.Now().Add(wait)
	for {
		err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB) // #nosec G115 -- a descriptor fits an int.
		if err == nil {
			return f, nil
		}
		if !errors.Is(err, syscall.EWOULDBLOCK) || !time.Now().Before(deadline) {
			_ = f.Close()
			if errors.Is(err, syscall.EWOULDBLOCK) {
				return nil, fmt.Errorf("waiting for the retained directory's lock: %w", errTxnBusy)
			}
			return nil, err
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// readRetainedMarker reads dir's marker. ok is false for a directory with none,
// one that isn't a plain file, or one that is not valid.
func readRetainedMarker(dir string) (m retainedMarker, ok bool) {
	m, exists, err := loadRetainedMarker(dir)
	return m, exists && err == nil
}

// loadRetainedMarker reads dir's marker. exists is false only when there is no
// retained.json at all, which is a directory that isn't ours. Anything else that
// keeps the marker from being read or accepted is an error: the directory is
// ours and its place in the order is unknown, so it can't be skipped.
func loadRetainedMarker(dir string) (m retainedMarker, exists bool, err error) {
	f, err := os.OpenFile(filepath.Join(dir, txnRetainedMarkerName), os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0) // #nosec G304 -- inside a retained operation directory.
	if errors.Is(err, fs.ErrNotExist) {
		return m, false, nil
	}
	if err != nil {
		return m, true, err
	}
	defer func() { _ = f.Close() }()
	info, err := txnFstat(f)
	if err != nil {
		return m, true, err
	}
	if !info.Mode().IsRegular() {
		return m, true, errors.New("the retained marker is not a regular file")
	}
	data, err := io.ReadAll(io.LimitReader(f, txnRetainedMarkerMax+1))
	if err != nil {
		return m, true, err
	}
	if len(data) > txnRetainedMarkerMax {
		return m, true, errors.New("the retained marker is too large")
	}
	if err := json.Unmarshal(data, &m); err != nil {
		return retainedMarker{}, true, err
	}
	if m.Version != txnRetainedVersion || m.Seq == 0 {
		return retainedMarker{}, true, errors.New("the retained marker is not a valid one")
	}
	return m, true, nil
}

// dirBytes is the total size of the regular files below dir. Links are not
// followed and anything it can't read counts for nothing.
func dirBytes(dir string) int64 {
	var total int64
	_ = filepath.WalkDir(dir, func(_ string, d fs.DirEntry, err error) error {
		if err != nil || !d.Type().IsRegular() {
			return nil
		}
		if info, err := d.Info(); err == nil {
			total += info.Size()
		}
		return nil
	})
	return total
}

// listRetained returns the retained operation directories that have a valid
// marker, oldest first: by sequence, then by the time they were retained, then
// by name. Each entry is looked at without following a link, and what isn't a
// plain directory with an operation name and a marker file is skipped. A
// directory whose marker file can't be read or isn't valid is an error, not a
// skip: it is ours and its place in the order is unknown, so going on would
// hand its sequence to the next one. A retained directory that is itself a link
// is an error too: it would move backups to wherever the link points. One that
// doesn't exist is empty.
func listRetained(retained string) ([]retainedOp, error) {
	info, err := os.Lstat(retained)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if !info.IsDir() {
		return nil, fmt.Errorf("the retained directory %s is not a directory", retained)
	}
	entries, err := os.ReadDir(retained)
	if err != nil {
		return nil, err
	}
	var ops []retainedOp
	for _, e := range entries {
		if !txnOpNameRe.MatchString(e.Name()) {
			continue
		}
		dir := filepath.Join(retained, e.Name())
		if info, err := os.Lstat(dir); err != nil || !info.IsDir() {
			continue
		}
		m, exists, err := loadRetainedMarker(dir)
		if err != nil {
			return nil, fmt.Errorf("reading the marker of the retained directory %s: %w", e.Name(), err)
		}
		if !exists {
			continue
		}
		// A time that doesn't parse is the zero time: the oldest.
		at, _ := time.Parse(time.RFC3339Nano, m.At)
		ops = append(ops, retainedOp{name: e.Name(), seq: m.Seq, at: at, bytes: dirBytes(dir)})
	}
	slices.SortFunc(ops, func(a, b retainedOp) int {
		if a.seq != b.seq {
			if a.seq < b.seq {
				return -1
			}
			return 1
		}
		if c := a.at.Compare(b.at); c != 0 {
			return c
		}
		return strings.Compare(a.name, b.name)
	})
	return ops, nil
}

// syncRetrying syncs dir, trying a bounded number of times.
func syncRetrying(dir string) error {
	var err error
	for range max(txnRetainSyncTries, 1) {
		if err = syncDirPath(dir); err == nil {
			return nil
		}
	}
	return err
}

// retainOpDir moves an operation directory, journal and backups, into the
// retained directory under the same name with one rename, so the backups are
// never in a half-removed state. Under the retained directory's lock it first
// stamps the directory with a marker holding the next sequence number and the
// time, so the directory has its place in the order the moment it appears. It
// returns where the directory is now. Past txnMaxRetained directories or
// txnMaxRetainedBytes bytes older retained directories are removed, a stack's
// own first (see pruneRetained).
//
// An error means nothing moved, and the operation directory is where it was. Once
// the rename has happened the directory is retained: a parent that can't be
// synced after a few tries is logged, and is not a failure.
//
// This is for a recovery that restored nothing because it could not tell the
// stack's files from someone else's work: the backups may be the only copy of a
// file an operator wrote, so they are kept, not deleted with the journal.
func retainOpDir(opDir, retained string) (string, error) {
	if err := mkdirAllDurable(retained, 0o700); err != nil {
		return "", fmt.Errorf("creating the retained directory: %w", err)
	}
	lock, err := lockRetained(retained)
	if err != nil {
		return "", fmt.Errorf("locking the retained directory: %w", err)
	}
	defer func() { _ = lock.Close() }()
	ops, err := listRetained(retained)
	if err != nil {
		return "", fmt.Errorf("reading the retained directory: %w", err)
	}
	seq := uint64(1)
	if len(ops) > 0 {
		seq = ops[len(ops)-1].seq + 1
	}
	data, err := json.Marshal(retainedMarker{Version: txnRetainedVersion, Seq: seq, At: time.Now().UTC().Format(time.RFC3339Nano)})
	if err != nil {
		return "", err
	}
	if _, err := writeFileDurably(filepath.Join(opDir, txnRetainedMarkerName), data, 0o600); err != nil {
		return "", fmt.Errorf("marking the operation directory: %w", err)
	}
	dest := filepath.Join(retained, filepath.Base(opDir))
	if err := txnRename(opDir, dest); err != nil {
		return "", fmt.Errorf("moving the operation directory aside: %w", err)
	}
	// The directory is retained from here on. The syncs only make the move
	// durable, so a failure is logged and the directory is not reported pending.
	for _, dir := range []string{retained, filepath.Dir(opDir)} {
		if err := syncRetrying(dir); err != nil {
			slog.Warn("a retained compose transaction was moved aside but the move could not be made durable", "dir", applog.Sanitize(dir), "error", applog.Sanitize(err.Error()))
		}
	}
	pruneRetained(retained, filepath.Base(opDir))
	return dest, nil
}

// retainedKey is what a retained operation directory counts toward when
// pruning: the stack its journal names, by stacks directory and name, or itself,
// by op, when the journal can't say which stack it holds. The zero value is a
// directory with nothing to protect.
type retainedKey struct {
	stacksDir, own, op string
}

// retainedStack is the key of a retained operation directory, from the journal
// inside it. The stack is the journal's cleaned StacksDir with its Own, which is
// folded the way the stack locks are, so names that are one directory on a
// case-insensitive volume are one stack.
//
// Only a directory holding nothing but its marker has nothing to protect and
// gives the zero key. Any other whose journal doesn't give this version, a usable
// Own and an absolute StacksDir is its own key, since it may hold the only copy
// of a stack's files: a journal of another version can be what a downgrade left
// behind. Nothing in a journal that fails its checksum is used.
//
// The lookup is bounded: it reads at most one byte past txnMaxJournal and two
// directory entries, follows no link and doesn't block on a FIFO.
func retainedStack(retained, name string) retainedKey {
	unknown := retainedKey{op: name}
	dir := filepath.Join(retained, name)
	f, err := os.OpenFile(filepath.Join(dir, txnJournalName), os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK|syscall.O_CLOEXEC, 0) // #nosec G304 -- inside a retained operation directory.
	if errors.Is(err, fs.ErrNotExist) && holdsOnlyMarker(dir) {
		return retainedKey{}
	}
	if err != nil {
		return unknown
	}
	defer func() { _ = f.Close() }()
	if info, err := txnFstat(f); err != nil || !info.Mode().IsRegular() {
		return unknown
	}
	file, err := io.ReadAll(io.LimitReader(f, txnMaxJournal+1))
	if err != nil || int64(len(file)) > txnMaxJournal {
		return unknown
	}
	data, err := openJournal(file)
	if err != nil {
		return unknown
	}
	var j struct {
		Version   int    `json:"version"`
		StacksDir string `json:"stacksDir"`
		Own       string `json:"own"`
	}
	if json.Unmarshal(data, &j) != nil || j.Version != txnJournalVersion || !validRel(j.Own) || !filepath.IsAbs(j.StacksDir) {
		return unknown
	}
	return retainedKey{stacksDir: filepath.Clean(j.StacksDir), own: foldStackKey(j.Own)}
}

// txnReadRetained lists an open retained directory, a variable so tests can fail
// it.
var txnReadRetained = func(d *os.File, n int) ([]os.DirEntry, error) { return d.ReadDir(n) }

// holdsOnlyMarker reports whether dir has nothing in it but retained.json. A
// directory that can't be listed is not known to.
func holdsOnlyMarker(dir string) bool {
	d, err := os.OpenFile(dir, os.O_RDONLY|syscall.O_DIRECTORY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK|syscall.O_CLOEXEC, 0) // #nosec G304 -- a retained operation directory.
	if err != nil {
		return false
	}
	defer func() { _ = d.Close() }()
	entries, err := txnReadRetained(d, 2)
	if err != nil && !errors.Is(err, io.EOF) {
		return false
	}
	return len(entries) == 0 || (len(entries) == 1 && entries[0].Name() == txnRetainedMarkerName)
}

// Prune states of a retained directory.
const (
	pruneHeld   = iota // still there and a candidate
	pruneGone          // removed
	pruneFailed        // still there, removal failed, not tried again
)

// nextPrune picks the retained directory to remove next, an index into ops
// (oldest first), or -1 when nothing may go. keep is never picked. Directories
// with nothing to protect go first, oldest first. Then the oldest one with a
// later directory of its stack still present, so a stack's newest is never taken
// while some other stack has a surplus. A directory whose removal failed is
// still present. Only when there is no surplus is the oldest taken, which is
// what keeps the global bounds hard.
func nextPrune(ops []retainedOp, stacks []retainedKey, state []int, keep string) int {
	later := map[retainedKey]bool{}
	empty, surplus, oldest := -1, -1, -1
	// Newest first, so later holds the stacks present after each directory and
	// each choice ends on the oldest that qualifies.
	for i := len(ops) - 1; i >= 0; i-- {
		if state[i] == pruneGone {
			continue
		}
		if state[i] == pruneHeld && ops[i].name != keep {
			oldest = i
			switch {
			case stacks[i] == retainedKey{}:
				empty = i
			case later[stacks[i]]:
				surplus = i
			}
		}
		later[stacks[i]] = true
	}
	if empty >= 0 {
		return empty
	}
	if surplus >= 0 {
		return surplus
	}
	return oldest
}

// pruneRetained removes retained operation directories until at most
// txnMaxRetained are left holding at most txnMaxRetainedBytes bytes. keep, the
// one just retained, is never chosen, even when it alone is over the byte
// budget, which is logged. Only a directory with a valid marker is a candidate.
//
// The order is per stack, so one stack's churn can't evict another's: a
// directory with nothing to protect goes first, then the oldest directory of a
// stack that has another one retained after it, and only when every stack is
// down to its newest does the oldest of those go. A directory whose stack can't
// be determined counts as a stack of its own (see retainedStack). The directory
// a stack keeps last can be the only copy of its files that an interrupted
// update replaced.
//
// The caller holds the retained directory's lock. A failure only logs: what is
// retained is already safe.
func pruneRetained(retained, keep string) {
	sweepPruned(retained)
	ops, err := listRetained(retained)
	if err != nil {
		slog.Error("could not list the retained compose transactions", "dir", applog.Sanitize(retained), "error", applog.Sanitize(err.Error()))
		return
	}
	if keep == "" && len(ops) > 0 {
		// A startup pass has no operation just retained: the newest stays.
		keep = ops[len(ops)-1].name
	}
	count := len(ops)
	var total int64
	for _, o := range ops {
		total += o.bytes
	}
	var stacks []retainedKey
	state := make([]int, len(ops))
	for count > txnMaxRetained || total > txnMaxRetainedBytes {
		if stacks == nil {
			// Only a pass over a bound reads the journals.
			stacks = make([]retainedKey, len(ops))
			for i, o := range ops {
				stacks[i] = retainedStack(retained, o.name)
			}
		}
		i := nextPrune(ops, stacks, state, keep)
		if i < 0 {
			break
		}
		o := ops[i]
		if err := removeRetained(retained, o.name); err != nil {
			state[i] = pruneFailed
			slog.Error("could not remove an old retained compose transaction", "op", o.name, "error", applog.Sanitize(err.Error()))
			continue
		}
		state[i] = pruneGone
		count--
		total -= o.bytes
		slog.Info("removed an old retained compose transaction", "op", o.name, "kept", count, "bytes", total)
	}
	if total > txnMaxRetainedBytes {
		slog.Warn("the retained compose transaction directories are over their size bound, only the one just retained and any that could not be removed are left", "op", keep, "bytes", total, "limit", txnMaxRetainedBytes)
	}
}

// txnRemoveAll removes a directory tree, a variable so tests can interrupt it.
var txnRemoveAll = os.RemoveAll

// removeRetained removes a retained operation directory crash-safely. The
// directory is first renamed to a name that is not an operation's, and the
// parent synced, so an interruption part-way through the removal leaves a
// directory sweepPruned finds and finishes, never an operation-named directory
// whose marker is gone and which would then sit outside both bounds for good.
// An error means the directory is still where it was. Once it has been renamed
// it no longer counts, so a removal that fails after that is logged and left to
// sweepPruned, and is not an error.
func removeRetained(retained, name string) error {
	pruning := filepath.Join(retained, txnPruningPrefix+name)
	if err := txnRename(filepath.Join(retained, name), pruning); err != nil {
		return err
	}
	if err := syncRetrying(retained); err != nil {
		slog.Warn("a retained compose transaction was renamed for removal but the rename could not be made durable", "op", name, "error", applog.Sanitize(err.Error()))
		return nil
	}
	if err := txnRemoveAll(pruning); err != nil {
		slog.Error("could not finish removing an old retained compose transaction, the next pass will", "op", name, "error", applog.Sanitize(err.Error()))
	}
	return nil
}

// sweepPruned finishes the removals an earlier run was interrupted in: the
// directories removeRetained renamed and did not get to remove. Only a plain
// directory with the exact name is touched, and no link is followed. The
// caller holds the lock. A failure only logs, and the next pass tries again.
func sweepPruned(retained string) {
	info, err := os.Lstat(retained)
	if err != nil || !info.IsDir() {
		return
	}
	entries, err := os.ReadDir(retained)
	if err != nil {
		return
	}
	for _, e := range entries {
		rest, ok := strings.CutPrefix(e.Name(), txnPruningPrefix)
		if !ok || !txnOpNameRe.MatchString(rest) {
			continue
		}
		path := filepath.Join(retained, e.Name())
		if info, err := os.Lstat(path); err != nil || !info.IsDir() {
			continue
		}
		if err := syncRetrying(retained); err != nil {
			slog.Warn("could not make the retained compose transaction's pruning rename durable", "op", rest, "error", applog.Sanitize(err.Error()))
			return
		}
		if err := txnRemoveAll(path); err != nil {
			slog.Error("could not finish removing a retained compose transaction", "op", rest, "error", applog.Sanitize(err.Error()))
			continue
		}
		slog.Info("finished removing a retained compose transaction an earlier run began to remove", "op", rest)
	}
}

// reconcileRetained applies the retention bounds to what an earlier run left,
// under the lock, which it only takes if it is free: another process holding it
// is retaining or pruning already, and startup has no reason to wait for that.
// A retained directory that doesn't exist has nothing to prune, and isn't made.
func (cm *ComposeManager) reconcileRetained() {
	retained, err := cm.retainedDir()
	if err != nil {
		return
	}
	if _, err := os.Lstat(retained); err != nil {
		if !errors.Is(err, fs.ErrNotExist) {
			slog.Error("could not look at the retained compose transactions", "dir", applog.Sanitize(retained), "error", applog.Sanitize(err.Error()))
		}
		return
	}
	lock, err := tryLockRetained(retained)
	if errors.Is(err, errTxnBusy) {
		slog.Debug("the retained compose transactions are being worked on by another process, not reconciled now", "dir", applog.Sanitize(retained))
		return
	}
	if err != nil {
		slog.Error("could not lock the retained compose transactions", "dir", applog.Sanitize(retained), "error", applog.Sanitize(err.Error()))
		return
	}
	defer func() { _ = lock.Close() }()
	pruneRetained(retained, "")
}
