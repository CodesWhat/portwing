// SPDX-License-Identifier: MIT

package docker

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"
)

// A displaced entry that settle keeps does not stay in the stack directory. The
// stack can be a build context (`COPY . .`), and the entry's name matches no
// .dockerignore line written for the file it displaced, so it would end up in
// an image. The aside stays a same-directory rename while the restore runs, which
// is what makes preserving it atomic. When settle decides to keep it, its bytes
// and mode are copied into the operation directory under displaced/, with a
// sidecar naming the stack file they belong to, and only then is the aside
// unlinked from the stack. The operation directory is retained with the copies
// in it, so they count toward the retention bounds with the backups.
//
// A crash between the copy and the unlink leaves both, and the next settle
// finds the identical copy, rewrites the sidecar and only unlinks. A copy that
// differs from what it finds in its slot is never overwritten: it goes to the
// next free slot.
const (
	txnDisplacedKeepDir = "displaced"
	txnDisplacedSidecar = ".json"
	txnDisplacedTmp     = ".tmp"
)

// txnKeepWriter wraps the file a kept copy is written through, a variable so
// tests can fail the write the way a full disk does.
var txnKeepWriter = func(f *os.File) io.Writer { return f }

// What one operation may keep. A name only the agent could have made is still
// not a bound on how many of them a workload can fill with content: the stack
// directory is writable by the workload, the state directory isn't, and the
// copies go into the state directory. So an operation keeps at most
// txnMaxKeptCopies copies and txnMaxKeptBytes bytes. The bytes are the size of
// the backups' own bound, so with them an operation stays within the retained
// directory's txnMaxRetainedBytes. The count is well above what an update
// that changes a stack's files and a workload saving a few of them makes. Past
// either, the entry stays in the stack as an entry that can't be copied does.
// Variables so tests can lower them.
var (
	txnMaxKeptCopies int64 = 256
	txnMaxKeptBytes        = txnMaxBackupTotal
)

// keepResult is what keepAside did with an aside.
type keepResult int

const (
	// keepMoved: the bytes are in the operation directory and the aside is gone
	// from the stack.
	keepMoved keepResult = iota
	// keepStays: the aside can't be copied (it isn't a regular file, or it is
	// larger than a backup may be), so it stays in the stack.
	keepStays
	// keepSwapped: the aside was copied, but the name holds another entry by
	// the time it would be removed. The copy is kept and the new entry stays.
	keepSwapped
	// keepGone: the aside was not there.
	keepGone
	// keepOverBudget: the operation has already kept as much as it may (see
	// txnMaxKeptCopies), so the aside stays in the stack.
	keepOverBudget
	// keepUnreadable: the agent may not open the aside, so it stays in the
	// stack. Trying again would give the same answer.
	keepUnreadable
)

// displacedCopy is the sidecar of a kept copy: which stack file the bytes were
// displaced from, and what to put back to recover it.
type displacedCopy struct {
	Rel    string `json:"rel"`
	Aside  string `json:"aside"`
	Mode   uint32 `json:"mode"`
	Size   int64  `json:"size"`
	SHA256 string `json:"sha256"`
}

// keepSlotName is the k'th slot for aside number n: n, n-1, n-2 and so on.
func keepSlotName(n, k int) string {
	if k == 0 {
		return strconv.Itoa(n)
	}
	return strconv.Itoa(n) + "-" + strconv.Itoa(k)
}

// retainedCopyPath is where the copy in slot ends up once the operation
// directory is retained, for the log.
func (d *displacer) retainedCopyPath(slot string) string {
	retained := filepath.Join(filepath.Dir(filepath.Dir(d.opDir)), txnRetainedDirName)
	return filepath.Join(retained, d.opID, txnDisplacedKeepDir, slot)
}

// keepAside moves the displaced entry dispRel (change rel, aside number n) out
// of the stack into the operation directory. An error means the entry is still
// in the stack, with a copy possibly beside it, and the journal stays pending.
// It returns the slot the bytes are in.
func (d *displacer) keepAside(dispRel, rel string, n int) (keepResult, string, error) {
	f, err := txnOpenPinned(d.pin, dispRel)
	if errors.Is(err, fs.ErrPermission) {
		return keepUnreadable, "", nil
	}
	if err != nil {
		_, present, cerr := classifyOpenError(err)
		switch {
		case cerr != nil:
			return keepStays, "", cerr
		case !present:
			return keepGone, "", nil
		}
		// A link, directory or special file: there are no bytes to copy.
		return keepStays, "", nil
	}
	defer func() { _ = f.Close() }()
	info, err := txnFstat(f)
	if err != nil {
		return keepStays, "", err
	}
	id, err := fileIDOfFd(int(f.Fd())) // #nosec G115 -- a descriptor fits an int.
	if err != nil {
		return keepStays, "", err
	}
	if info.Size() > txnMaxBackupFile {
		return keepStays, "", nil
	}
	h := sha256.New()
	size, err := copyToHash(h, io.LimitReader(txnHashRead(f), txnMaxBackupFile+1))
	if err != nil {
		return keepStays, "", err
	}
	if size > txnMaxBackupFile {
		return keepStays, "", nil
	}
	sum := hex.EncodeToString(h.Sum(nil))
	mode := info.Mode().Perm()

	dir := filepath.Join(d.opDir, txnDisplacedKeepDir)
	if err := mkdirAllDurable(dir, 0o700); err != nil {
		return keepStays, "", fmt.Errorf("creating the directory for kept copies: %w", err)
	}
	slot, found, err := d.keepSlot(dir, n, sum, mode)
	if err != nil {
		return keepStays, "", err
	}
	if !found {
		if err := d.loadKept(dir); err != nil {
			return keepStays, "", err
		}
		if d.keptCount >= txnMaxKeptCopies || d.keptBytes+size > txnMaxKeptBytes {
			return keepOverBudget, "", nil
		}
		if _, err := f.Seek(0, io.SeekStart); err != nil {
			return keepStays, "", err
		}
		if err := writeKeptCopy(dir, slot, f, mode, size, sum); err != nil {
			return keepStays, "", err
		}
		d.keptCount++
		d.keptBytes += size
	}
	meta, err := json.Marshal(displacedCopy{Rel: rel, Aside: dispRel, Mode: uint32(mode), Size: size, SHA256: sum})
	if err != nil {
		return keepStays, "", err
	}
	if _, err := writeFileDurably(filepath.Join(dir, slot+txnDisplacedSidecar), meta, 0o600); err != nil {
		return keepStays, "", fmt.Errorf("recording a kept copy: %w", err)
	}
	txnStep("kept-copied", d.opDir)
	swapped, err := unlinkInspected(d.pin, dispRel, id)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return keepStays, "", fmt.Errorf("removing the displaced entry after its copy was kept: %w", err)
	}
	if swapped {
		// Another entry holds the name now. The copy and its sidecar are kept
		// and the entry stays, as one the undo doesn't own.
		return keepSwapped, slot, nil
	}
	// The unlink only needs to be durable so the entry doesn't come back after a
	// power loss, and if it does the next settle finds the copy and unlinks it
	// again: a failed sync is logged and is not a failure.
	if err := syncPinnedDir(d.pin, filepath.Dir(dispRel)); err != nil {
		slog.Warn("syncing a compose stack directory after a displaced copy was moved out failed", "dir", boundLog(filepath.Dir(dispRel), logNameBytes), "error", boundLog(err.Error(), logSampleBytes))
	}
	return keepMoved, slot, nil
}

// loadKept reads how many copies and bytes dir already holds, once. A copy is
// a regular file that is not a sidecar or a temp file.
func (d *displacer) loadKept(dir string) error {
	if d.keptLoaded {
		return nil
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return fmt.Errorf("counting the kept copies: %w", err)
	}
	var count, total int64
	for _, e := range entries {
		name := e.Name()
		if strings.HasSuffix(name, txnDisplacedSidecar) || strings.HasSuffix(name, txnDisplacedTmp) {
			continue
		}
		info, err := e.Info()
		if err != nil {
			return fmt.Errorf("counting the kept copies: %w", err)
		}
		if info.Mode().IsRegular() {
			count++
			total += info.Size()
		}
	}
	d.keptCount, d.keptBytes, d.keptLoaded = count, total, true
	return nil
}

// keepSlot finds the slot for a copy with this hash and mode: the first slot of
// aside n that holds identical bytes with the same permission bits (found), or
// else the first free one. A slot with other bytes or another mode is never
// reused, since its sidecar would be rewritten to describe an entry it does not
// hold.
func (d *displacer) keepSlot(dir string, n int, sum string, mode os.FileMode) (slot string, found bool, err error) {
	for k := range displacedSlots {
		slot = keepSlotName(n, k)
		info, err := os.Lstat(filepath.Join(dir, slot))
		if errors.Is(err, fs.ErrNotExist) {
			return slot, false, nil
		}
		if err != nil {
			return "", false, err
		}
		if info.Mode().IsRegular() && info.Mode().Perm() != mode.Perm() {
			continue
		}
		have, err := hashBackup(d.opDir, filepath.Join(txnDisplacedKeepDir, slot), nil)
		if err != nil {
			return "", false, fmt.Errorf("reading the kept copy %s: %w", slot, err)
		}
		if have == sum {
			return slot, true, nil
		}
	}
	return "", false, fmt.Errorf("more than %d different copies of displaced entry %d were kept", displacedSlots, n)
}

// writeKeptCopy writes the bytes of src to dir/slot through a temp file: fsync,
// rename, then fsync the directory. The file gets the permission bits of the
// entry it was copied from. What was written is checked against size and sum,
// since an entry a workload still holds open can change while it is read.
func writeKeptCopy(dir, slot string, src io.Reader, mode os.FileMode, size int64, sum string) error {
	tmp := filepath.Join(dir, slot+txnDisplacedTmp)
	dst, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC|unix.O_NOFOLLOW, 0o600) // #nosec G304 -- inside the operation directory.
	if err != nil {
		return err
	}
	fail := func(err error) error {
		_ = dst.Close()
		_ = os.Remove(tmp)
		return err
	}
	h := sha256.New()
	buf := hashBufs.Get().(*[]byte)
	n, err := io.CopyBuffer(io.MultiWriter(txnKeepWriter(dst), h), io.LimitReader(src, size+1), *buf)
	hashBufs.Put(buf)
	if err != nil {
		return fail(err)
	}
	if n != size || hex.EncodeToString(h.Sum(nil)) != sum {
		return fail(errors.New("the displaced entry changed while it was being copied"))
	}
	if err := dst.Chmod(mode); err != nil {
		return fail(err)
	}
	if err := txnFsync(dst); err != nil {
		return fail(err)
	}
	if err := dst.Close(); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	if err := txnRename(tmp, filepath.Join(dir, slot)); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return syncDirPath(dir)
}

// hasKeptCopies reports whether the operation directory holds kept copies,
// from this pass or an earlier one that was cut off before the directory was
// retained: it must be retained, never retired with the journal.
func (d *displacer) hasKeptCopies() (bool, error) {
	return opDirHasKeptCopies(d.opDir)
}

// opDirHasKeptCopies reports whether opDir holds kept copies, which are the
// only copy of a workload's save: retireOpDir never removes such a directory.
func opDirHasKeptCopies(opDir string) (bool, error) {
	entries, err := os.ReadDir(filepath.Join(opDir, txnDisplacedKeepDir))
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return len(entries) > 0, nil
}
