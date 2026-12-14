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
	bytes int64
}

// lockRetained takes the exclusive lock that serializes retaining and pruning
// across processes, waiting for it a bounded time. The lock file is in the state
// directory, beside the retained directory and not in it.
func lockRetained(retained string) (*os.File, error) {
	f, err := os.OpenFile(retained+txnRetainedLockSuffix, os.O_RDWR|os.O_CREATE|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0o600) // #nosec G304 -- beside the retained directory in the state directory.
	if err != nil {
		return nil, err
	}
	deadline := time.Now().Add(txnRetainedLockWait)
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
	f, err := os.OpenFile(filepath.Join(dir, txnRetainedMarkerName), os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0) // #nosec G304 -- inside a retained operation directory.
	if err != nil {
		return m, false
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return m, false
	}
	data, err := io.ReadAll(io.LimitReader(f, txnRetainedMarkerMax+1))
	if err != nil || len(data) > txnRetainedMarkerMax {
		return m, false
	}
	if json.Unmarshal(data, &m) != nil || m.Version != txnRetainedVersion || m.Seq == 0 {
		return retainedMarker{}, false
	}
	return m, true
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
// marker, oldest first. Each entry is looked at without following a link, and
// what isn't a plain directory with an operation name and a marker is skipped.
// A retained directory that is itself a link is an error: it would move backups
// to wherever the link points. One that doesn't exist is empty.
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
		m, ok := readRetainedMarker(dir)
		if !ok {
			continue
		}
		ops = append(ops, retainedOp{name: e.Name(), seq: m.Seq, bytes: dirBytes(dir)})
	}
	slices.SortFunc(ops, func(a, b retainedOp) int {
		if a.seq != b.seq {
			if a.seq < b.seq {
				return -1
			}
			return 1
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
// txnMaxRetainedBytes bytes the oldest retained directories are removed.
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

// pruneRetained removes the oldest retained operation directories until at most
// txnMaxRetained are left holding at most txnMaxRetainedBytes bytes. keep, the
// one just retained, is never chosen, even when it alone is over the byte
// budget, which is logged. Only a directory with a valid marker is a candidate.
// The caller holds the retained directory's lock. A failure only logs: what is
// retained is already safe.
func pruneRetained(retained, keep string) {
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
	for _, o := range ops {
		if count <= txnMaxRetained && total <= txnMaxRetainedBytes {
			break
		}
		if o.name == keep {
			continue
		}
		if err := retireOpDir(filepath.Join(retained, o.name)); err != nil {
			slog.Error("could not remove an old retained compose transaction", "op", o.name, "error", applog.Sanitize(err.Error()))
			continue
		}
		count--
		total -= o.bytes
		slog.Info("removed the oldest retained compose transaction", "op", o.name, "kept", count, "bytes", total)
	}
	if total > txnMaxRetainedBytes {
		slog.Warn("the retained compose transaction directories are over their size bound, only the newest is left and is kept", "op", keep, "bytes", total, "limit", txnMaxRetainedBytes)
	}
}

// reconcileRetained applies the retention bounds to what an earlier run left,
// under the lock. A retained directory that doesn't exist has nothing to prune,
// and isn't made.
func (cm *ComposeManager) reconcileRetained() {
	retained := cm.retainedDir()
	if _, err := os.Lstat(retained); err != nil {
		if !errors.Is(err, fs.ErrNotExist) {
			slog.Error("could not look at the retained compose transactions", "dir", applog.Sanitize(retained), "error", applog.Sanitize(err.Error()))
		}
		return
	}
	lock, err := lockRetained(retained)
	if err != nil {
		slog.Error("could not lock the retained compose transactions", "dir", applog.Sanitize(retained), "error", applog.Sanitize(err.Error()))
		return
	}
	defer func() { _ = lock.Close() }()
	pruneRetained(retained, "")
}
