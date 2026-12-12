// SPDX-License-Identifier: MIT

package docker

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"syscall"

	"golang.org/x/sys/unix"

	applog "github.com/codeswhat/portwing/internal/log"
)

// stackTxn applies a request's file changes to the stacks directory so they
// can be undone. Compose reads the stack from disk, so the compose input guard
// can only validate a new stack once its files are in place. The guard runs
// under the stack lock, and a stack that fails it must not stay replaced, so
// every replaced or removed file keeps a backup until the launch, and rollback
// puts the previous files back.
//
// The backups and a journal of the changes live in a private operation
// directory outside the stacks directory, so a build can't read them as part
// of its context, and a crash between two renames leaves enough on disk for
// RecoverComposeTxns to put the previous revision back. The operation
// directory is flocked for as long as the transaction is live, so recovery in
// another agent sharing the state directory can tell a live one from an
// abandoned one.
//
// Every file operation goes through a root opened on the stack's own
// directory, and that directory is pinned the way the sandbox pins it
// (pinStackDir): opened one component at a time without following a link, with
// its device and inode in the journal, so a rollback after a crash only ever
// touches the directory the update started in.
//
// The zero value is ready to use. mark, commit and rollback are no-ops once the
// transaction has finished, which lets a caller defer rollback.
type stackTxn struct {
	cm *ComposeManager
	// root is the stacks directory. Only the stack's own directory, which may
	// not exist yet, is reached through it.
	root *os.Root
	// stacksDir is the absolute stacks directory root was opened on.
	stacksDir string
	// base is the directory operation directories are created under. Empty
	// means a temporary directory, which has no crash recovery.
	base string
	// opDir holds journal.json and the backups. It is created on first use.
	opDir string
	// lock is the flock on opDir, held until the transaction finishes.
	lock *os.File
	// own is the stack's own physical directory, relative to the stacks
	// directory. Only directories at or below it are rolled back: the request
	// holds that directory's lock exclusively, but only shares the locks of the
	// directories above it, where a sibling stack may be deploying into the
	// same parent right now. Those parents are left in place, empty.
	own string
	// ownCreated is set when the stack's directory didn't exist and this
	// transaction creates it.
	ownCreated bool
	ownID      *dirID
	// pin and stack are the stack's own directory: pin names it without
	// following a link and stack is the root every file operation goes through.
	pin   *os.File
	stack *os.Root

	// changes are relative to the stack directory. The first backed of them have
	// their backups on disk, and only those can have been applied.
	changes []stackChange
	backed  int
	// dirs are the directories below the stack's own that the transaction
	// creates, again relative to it.
	dirs  []string
	seen  map[string]bool
	bytes int64
	// marked is set once the journal says committed.
	marked bool
}

// dirID is a directory's identity.
type dirID struct {
	Dev uint64 `json:"dev"`
	Ino uint64 `json:"ino"`
}

func dirIDOf(info fs.FileInfo) (dirID, bool) {
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return dirID{}, false
	}
	return dirID{Dev: uint64(st.Dev), Ino: uint64(st.Ino)}, true // #nosec G115 -- identities are only compared.
}

type stackChange struct {
	Rel string `json:"rel"`
	// Backup names the copy of the previous file inside the operation
	// directory, "" when the file didn't exist before.
	Backup string `json:"backup"`
	// Mode, HasOwner, UID and GID describe the previous file and are set with
	// Backup.
	Mode     uint32 `json:"mode,omitempty"`
	HasOwner bool   `json:"hasOwner,omitempty"`
	UID      uint32 `json:"uid,omitempty"`
	GID      uint32 `json:"gid,omitempty"`
	// Staged is the temp file the new content is written to before it is
	// renamed over Rel, and Restore the one a rollback writes the backup to. Both
	// names are journaled before the files exist, so cleanup removes exactly
	// these and nothing else.
	Staged  string `json:"staged,omitempty"`
	Restore string `json:"restore,omitempty"`
}

const (
	txnJournalName    = "journal.json"
	txnJournalVersion = 2
	txnApplying       = "applying"
	txnCommitted      = "committed"
	// composeTxnDirName is the directory under the state directory that holds
	// one subdirectory per open transaction.
	composeTxnDirName = "compose-txn"
	// txnReadBatch is how many operation directories recovery lists at a time.
	txnReadBatch = 128
)

// The limits are variables so tests can lower them.
var (
	// txnMaxBackupFile and txnMaxBackupTotal bound what a transaction copies
	// into its backups. A stack file comes from a workload and can be much
	// larger than the request replacing it.
	txnMaxBackupFile  int64 = 64 << 20
	txnMaxBackupTotal int64 = 256 << 20
	// txnMaxChanges and txnMaxDirs bound the plan, and txnMaxJournal the encoded
	// journal, which recovery reads back with the same limit.
	txnMaxChanges       = 2048
	txnMaxDirs          = 2048
	txnMaxJournal int64 = 4 << 20
)

var (
	// txnStep is called at each point a crash would leave a different state on
	// disk. It is a variable so tests can panic at a chosen point and check what
	// recovery makes of it.
	txnStep = func(step, opDir string) {}
	// txnFsync, txnRename and txnChown are variables so tests can fail a durability
	// step and watch the order the steps run in.
	txnFsync  = func(f *os.File) error { return f.Sync() }
	txnRename = os.Rename
	txnChown  = func(f *os.File, uid, gid int) error { return f.Chown(uid, gid) }

	errTxnBusy = errors.New("compose transaction is in use")

	// txnOpNameRe is the name of an operation directory, and txnTmpNameRe the
	// name it has until it is locked. Recovery touches nothing else.
	txnOpNameRe  = regexp.MustCompile(`^[0-9a-f]{16}$`)
	txnTmpNameRe = regexp.MustCompile(`^tmp-[0-9a-f]{16}$`)
	txnBackupRe  = regexp.MustCompile(`^[0-9]{4,}\.bak$`)
)

// txnJournal is journal.json: what a restart needs to undo an interrupted
// transaction.
type txnJournal struct {
	Version   int    `json:"version"`
	StacksDir string `json:"stacksDir"`
	Own       string `json:"own"`
	// OwnID is the stack directory's identity, set once the backups are made.
	OwnID      *dirID `json:"ownId,omitempty"`
	OwnCreated bool   `json:"ownCreated,omitempty"`
	State      string `json:"state"`
	// Backed is how many of Changes have their backups on disk. The rest hadn't
	// been touched.
	Backed  int           `json:"backed"`
	Changes []stackChange `json:"changes"`
	Dirs    []string      `json:"dirs"`
}

// validRel reports whether p is a clean path below its base.
func validRel(p string) bool {
	return p != "" && p != "." && filepath.IsLocal(p) && filepath.Clean(p) == p
}

// validate checks every path in the journal before anything acts on it: the
// journal sits on disk, so it is input.
func (j *txnJournal) validate() error {
	if j.Version != txnJournalVersion {
		return errors.New("not a journal version this agent reads")
	}
	if !validRel(j.Own) {
		return errors.New("the stack directory is not a path inside the stacks directory")
	}
	if j.Backed < 0 || j.Backed > len(j.Changes) {
		return errors.New("the backup count is out of range")
	}
	if len(j.Changes) > txnMaxChanges || len(j.Dirs) > txnMaxDirs {
		return errors.New("the journal lists more entries than a transaction makes")
	}
	if j.Backed > 0 && j.OwnID == nil {
		return errors.New("the journal does not record the stack directory")
	}
	for _, c := range j.Changes {
		if !validRel(c.Rel) || (c.Staged != "" && !validRel(c.Staged)) || (c.Restore != "" && !validRel(c.Restore)) {
			return errors.New("a changed file is not a path inside the stack directory")
		}
		if c.Backup != "" && (!txnBackupRe.MatchString(c.Backup) || c.Restore == "") {
			return errors.New("a backup is named outside the operation directory or has no restore file")
		}
	}
	for _, d := range j.Dirs {
		if !validRel(d) {
			return errors.New("a created directory is not a path inside the stack directory")
		}
	}
	return nil
}

// open returns the stacks directory root the transaction works through,
// opening it on first use. The transaction closes it when it finishes.
func (t *stackTxn) open(cm *ComposeManager) (*os.Root, error) {
	if t.root != nil {
		return t.root, nil
	}
	abs, err := filepath.Abs(cm.stacksDir)
	if err != nil {
		return nil, err
	}
	root, err := os.OpenRoot(cm.stacksDir)
	if err != nil {
		return nil, err
	}
	t.cm = cm
	t.root = root
	t.stacksDir = abs
	t.base = cm.txnDir
	return root, nil
}

// physicalOwn is the stack directory's canonical path below the stacks
// directory, with any alias resolved: a stack named through a symlink is
// rolled back where its files actually are.
func (cm *ComposeManager) physicalOwn(root *os.Root, stackDir string) (string, error) {
	base, err := canonicalStackLockPath(cm.stacksDir)
	if err != nil {
		return "", fmt.Errorf("resolving the stacks directory: %w", err)
	}
	key, err := rootedStackLockPath(root, base, filepath.Clean(stackDir))
	if err != nil {
		return "", fmt.Errorf("resolving the stack directory: %w", err)
	}
	rel, err := filepath.Rel(base, key)
	if err != nil || !validRel(rel) {
		return "", fmt.Errorf("stack directory %q is not inside the stacks directory", stackDir)
	}
	return rel, nil
}

// setOwn records the transaction's stack directory.
func (t *stackTxn) setOwn(stackDir string) error {
	own, err := t.cm.physicalOwn(t.root, stackDir)
	if err != nil {
		return err
	}
	if t.own != "" && t.own != own {
		return errors.New("the stack directory changed during the update")
	}
	t.own = own
	return nil
}

// openPinnedStack opens the stack's own directory without following a link
// (pinStackDir) and returns it with a root on the same directory. Both are
// checked to be one directory, so a component swapped between the two opens is
// seen.
func (cm *ComposeManager) openPinnedStack(root *os.Root, own string) (*os.File, *os.Root, error) {
	base, err := canonicalStackLockPath(cm.stacksDir)
	if err != nil {
		return nil, nil, fmt.Errorf("resolving the stacks directory: %w", err)
	}
	pin, err := cm.pinStackDir(filepath.Join(base, own))
	if err != nil {
		return nil, nil, err
	}
	sub, err := root.OpenRoot(own)
	if err != nil {
		_ = pin.Close()
		return nil, nil, err
	}
	pinned, err := pin.Stat()
	if err != nil {
		_ = pin.Close()
		_ = sub.Close()
		return nil, nil, err
	}
	opened, err := sub.Stat(".")
	if err != nil || !os.SameFile(pinned, opened) {
		_ = pin.Close()
		_ = sub.Close()
		return nil, nil, errors.New("the stack directory changed while it was being opened")
	}
	return pin, sub, nil
}

// checkTxnOverlap refuses a transaction directory and a stacks directory where
// one is inside the other, after resolving links. A journal under the stacks
// directory would put backups in the build context, and a stacks directory
// under the journal would be taken for an operation directory. It fails closed
// when either can't be resolved.
func checkTxnOverlap(txnDir, stacksDir string) error {
	if stacksDir == "" {
		return nil
	}
	txn, err := canonicalStackLockPath(txnDir)
	if err != nil {
		return fmt.Errorf("resolving the transaction directory: %w", err)
	}
	stacks, err := canonicalStackLockPath(stacksDir)
	if err != nil {
		return fmt.Errorf("resolving the stacks directory: %w", err)
	}
	if pathWithin(stacks, txn) || pathWithin(txn, stacks) {
		return fmt.Errorf("the transaction directory %s and STACKS_DIR %s overlap", txn, stacks)
	}
	return nil
}

// ensureOpDir creates the operation directory. Under a configured state
// directory it is <state>/compose-txn/<id>; when that can't be created, or
// none is configured, it is a temporary directory, so the backups still stay
// out of the stack.
func (t *stackTxn) ensureOpDir() error {
	if t.opDir != "" {
		return nil
	}
	if t.base != "" {
		dir, lock, err := makeOpDir(t.base, t.stacksDir)
		if err == nil {
			t.opDir, t.lock = dir, lock
			return nil
		}
		slog.Warn("compose transaction directory is not usable, keeping this one's backups in a temporary directory without crash recovery", "dir", applog.Sanitize(t.base), "error", applog.Sanitize(err.Error()))
	}
	dir, err := os.MkdirTemp("", "portwing-compose-txn-")
	if err != nil {
		return fmt.Errorf("creating backup directory: %w", err)
	}
	if err := checkTxnOverlap(dir, t.stacksDir); err != nil {
		_ = os.Remove(dir)
		return fmt.Errorf("creating backup directory: %w", err)
	}
	t.opDir = dir
	return nil
}

// makeOpDir creates and locks an operation directory under base. It is made
// under a name recovery ignores, locked, and only then renamed to its final
// name, so a recovery scan never sees an unlocked directory it could take for
// an abandoned one.
func makeOpDir(base, stacksDir string) (string, *os.File, error) {
	if err := checkTxnOverlap(base, stacksDir); err != nil {
		return "", nil, err
	}
	if err := os.MkdirAll(base, 0o700); err != nil {
		return "", nil, err
	}
	// The state directory names compose-txn, and compose-txn names the
	// operation: each entry has to be durable before a journal in it is.
	if err := syncDirPath(filepath.Dir(base)); err != nil {
		return "", nil, err
	}
	if err := syncDirPath(base); err != nil {
		return "", nil, err
	}
	for range 8 {
		var id [8]byte
		_, _ = rand.Read(id[:]) // never returns an error (crypto/rand docs)
		name := hex.EncodeToString(id[:])
		tmp := filepath.Join(base, "tmp-"+name)
		if err := os.Mkdir(tmp, 0o700); err != nil {
			if errors.Is(err, fs.ErrExist) {
				continue
			}
			return "", nil, err
		}
		lock, err := lockOpDir(tmp)
		if err != nil {
			// A recovery scan took it first. Start over under another name.
			_ = os.Remove(tmp)
			if errors.Is(err, errTxnBusy) || errors.Is(err, fs.ErrNotExist) {
				continue
			}
			return "", nil, err
		}
		final := filepath.Join(base, name)
		if err := txnRename(tmp, final); err != nil {
			_ = lock.Close()
			_ = os.Remove(tmp)
			return "", nil, err
		}
		if err := syncDirPath(base); err != nil {
			_ = lock.Close()
			return "", nil, err
		}
		return final, lock, nil
	}
	return "", nil, errors.New("could not create a unique operation directory")
}

// lockOpDir opens an operation directory without following a link and takes
// its lock without waiting. It returns errTxnBusy when another holder has it.
func lockOpDir(dir string) (*os.File, error) {
	f, err := os.OpenFile(dir, os.O_RDONLY|syscall.O_DIRECTORY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0) // #nosec G304 -- an operation directory under the transaction directory.
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil { // #nosec G115 -- a descriptor fits an int.
		_ = f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, errTxnBusy
		}
		return nil, err
	}
	return f, nil
}

// syncDirFile flushes a directory's entries. Filesystems that can't sync a
// directory report EINVAL or ENOTSUP and are skipped: there is nothing more to
// ask of them.
func syncDirFile(f *os.File) error {
	err := txnFsync(f)
	if errors.Is(err, syscall.EINVAL) || errors.Is(err, syscall.ENOTSUP) {
		return nil
	}
	return err
}

func syncDirPath(dir string) error {
	d, err := os.Open(dir) // #nosec G304 -- a transaction or state directory.
	if err != nil {
		return err
	}
	defer func() { _ = d.Close() }()
	if err := syncDirFile(d); err != nil {
		return fmt.Errorf("syncing %s: %w", dir, err)
	}
	return nil
}

// syncRootDir syncs dir below r. A directory that is gone has nothing to sync.
func syncRootDir(r *os.Root, dir string) error {
	d, err := r.Open(dir)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		return err
	}
	defer func() { _ = d.Close() }()
	if err := syncDirFile(d); err != nil {
		return fmt.Errorf("syncing %s: %w", dir, err)
	}
	return nil
}

// affectedDirs lists the directories the journal's changes touched: each
// changed file's directory, each created directory and the one it was created
// in.
func affectedDirs(j *txnJournal) []string {
	set := map[string]bool{}
	for _, c := range j.Changes {
		set[filepath.Dir(c.Rel)] = true
	}
	for _, d := range j.Dirs {
		set[d] = true
		set[filepath.Dir(d)] = true
	}
	dirs := make([]string, 0, len(set))
	for d := range set {
		dirs = append(dirs, d)
	}
	slices.Sort(dirs)
	return dirs
}

// syncAffected flushes every directory the transaction changed, and the stack's
// own entry when the transaction created it.
func syncAffected(root, stack *os.Root, j *txnJournal) error {
	if stack != nil {
		for _, d := range affectedDirs(j) {
			if err := syncRootDir(stack, d); err != nil {
				return err
			}
		}
	}
	if j.OwnCreated {
		for _, d := range []string{j.Own, filepath.Dir(j.Own)} {
			if err := syncRootDir(root, d); err != nil {
				return err
			}
		}
	}
	return nil
}

func (t *stackTxn) journal(state string) *txnJournal {
	j := &txnJournal{
		Version:    txnJournalVersion,
		StacksDir:  t.stacksDir,
		Own:        t.own,
		OwnID:      t.ownID,
		OwnCreated: t.ownCreated,
		State:      state,
		Backed:     t.backed,
		Changes:    t.changes,
		Dirs:       t.dirs,
	}
	if j.Changes == nil {
		j.Changes = []stackChange{}
	}
	if j.Dirs == nil {
		j.Dirs = []string{}
	}
	return j
}

// writeJournal replaces journal.json atomically and durably: a temp file,
// fsync, rename, then fsync of the directory.
func (t *stackTxn) writeJournal(state string) error {
	if err := t.ensureOpDir(); err != nil {
		return err
	}
	data, err := json.Marshal(t.journal(state))
	if err != nil {
		return err
	}
	if int64(len(data)) > txnMaxJournal {
		return fmt.Errorf("the update changes too many files for one transaction (%d changes, %d directories)", len(t.changes), len(t.dirs))
	}
	if err := writeFileDurably(filepath.Join(t.opDir, txnJournalName), data, 0o600); err != nil {
		return fmt.Errorf("writing the transaction journal: %w", err)
	}
	return nil
}

// writeFileDurably writes data to path through a temp file in the same
// directory: fsync, rename, then fsync the directory.
func writeFileDurably(path string, data []byte, mode os.FileMode) error {
	tmp := path + ".tmp"
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, mode)
	if err != nil {
		return err
	}
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		_ = os.Remove(tmp)
		return err
	}
	if err := txnFsync(f); err != nil {
		_ = f.Close()
		_ = os.Remove(tmp)
		return err
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	if err := txnRename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return syncDirPath(filepath.Dir(path))
}

func backupName(n int) string {
	return fmt.Sprintf("%04d.bak", n)
}

// txnFile is one file of a transaction, relative to the stack directory. A
// staged file gets new content, and one that isn't is removed.
type txnFile struct {
	rel    string
	staged bool
}

// begin journals files, backs up what they replace, and arms the journal. The
// whole plan, every change, directory and temp name, is journaled once before
// anything is created, and a second time once the backups are durable. It
// returns the index of the first of files in t.changes. A file that isn't
// staged and doesn't exist has no change.
func (t *stackTxn) begin(files []txnFile) (int, error) {
	first, dirs := len(t.changes), len(t.dirs)
	if first+len(files) > txnMaxChanges {
		return first, fmt.Errorf("the update changes %d files, more than the %d one transaction can hold", first+len(files), txnMaxChanges)
	}
	if err := t.plan(files); err != nil {
		t.revert(first, dirs)
		return first, err
	}
	if len(t.changes) == first {
		return first, nil
	}
	if err := t.writeJournal(txnApplying); err != nil {
		t.revert(first, dirs)
		return first, err
	}
	txnStep("journal", t.opDir)
	return first, t.arm(first)
}

func (t *stackTxn) revert(changes, dirs int) {
	t.changes = t.changes[:changes]
	for _, d := range t.dirs[dirs:] {
		delete(t.seen, d)
	}
	t.dirs = t.dirs[:dirs]
}

// plan adds a change for each file. It reads the stack through the stacks
// directory root and creates nothing: the real checks happen when the files are
// opened through the pinned directory.
func (t *stackTxn) plan(files []txnFile) error {
	if t.stack == nil && !t.ownCreated {
		if _, err := t.root.Lstat(t.own); errors.Is(err, fs.ErrNotExist) {
			t.ownCreated = true
		}
	}
	for _, f := range files {
		c := stackChange{Rel: f.rel}
		info, err := t.root.Lstat(filepath.Join(t.own, f.rel))
		switch {
		case err == nil:
			if info.IsDir() {
				return fmt.Errorf("%q is a directory, not a file", f.rel)
			}
			if !info.Mode().IsRegular() {
				return fmt.Errorf("refusing non-regular file %q", f.rel)
			}
			c.Backup = backupName(len(t.changes))
			if c.Restore, err = t.tempName(f.rel, "r"); err != nil {
				return err
			}
		case errors.Is(err, fs.ErrNotExist):
			if !f.staged {
				continue
			}
		default:
			return fmt.Errorf("checking %q: %w", f.rel, err)
		}
		if f.staged {
			if c.Staged, err = t.tempName(f.rel, ""); err != nil {
				return err
			}
		}
		t.changes = append(t.changes, c)
		if err := t.noteMissingDirs(filepath.Dir(f.rel)); err != nil {
			return err
		}
	}
	return nil
}

// tempName picks a temp file name beside rel that doesn't exist.
func (t *stackTxn) tempName(rel, kind string) (string, error) {
	dir, base := filepath.Dir(rel), filepath.Base(rel)
	for range 8 {
		name := filepath.Join(dir, "."+base+".portwing-"+kind+stagingSuffix())
		if _, err := t.root.Lstat(filepath.Join(t.own, name)); err != nil {
			return name, nil
		}
	}
	return "", fmt.Errorf("could not pick a unique temp file for %q", rel)
}

// noteMissingDirs records the directories of dir that don't exist yet, so a
// rollback removes them again.
func (t *stackTxn) noteMissingDirs(dir string) error {
	if dir == "." || dir == "" {
		return nil
	}
	cur := ""
	for _, component := range strings.Split(filepath.Clean(dir), string(filepath.Separator)) {
		cur = filepath.Join(cur, component)
		if t.seen[cur] {
			continue
		}
		if _, err := t.root.Lstat(filepath.Join(t.own, cur)); err == nil {
			continue
		}
		if len(t.dirs) >= txnMaxDirs {
			return fmt.Errorf("the update creates more than the %d directories one transaction can hold", txnMaxDirs)
		}
		if t.seen == nil {
			t.seen = map[string]bool{}
		}
		t.seen[cur] = true
		t.dirs = append(t.dirs, cur)
	}
	return nil
}

// arm pins the stack directory, copies the backups of the changes from first
// on and journals that they are there. Nothing in the stack changes before
// this has returned.
func (t *stackTxn) arm(first int) error {
	if err := t.pinStack(); err != nil {
		return err
	}
	for i := first; i < len(t.changes); i++ {
		c := &t.changes[i]
		if c.Backup == "" {
			continue
		}
		if err := t.saveBackup(c); err != nil {
			return fmt.Errorf("keeping a backup: %w", err)
		}
		txnStep("backup", t.opDir)
	}
	if err := syncDirPath(t.opDir); err != nil {
		return err
	}
	prev := t.backed
	t.backed = len(t.changes)
	if err := t.writeJournal(txnApplying); err != nil {
		t.backed = prev
		return err
	}
	txnStep("armed", t.opDir)
	return nil
}

// pinStack creates the stack's directory when the transaction owns that, then
// opens it pinned and records its identity.
func (t *stackTxn) pinStack() error {
	if t.stack != nil {
		return nil
	}
	if t.ownCreated {
		if err := mkdirRootedNoSymlinks(t.root, t.own); err != nil {
			return err
		}
	}
	pin, sub, err := t.cm.openPinnedStack(t.root, t.own)
	if err != nil {
		return fmt.Errorf("opening the stack directory: %w", err)
	}
	info, err := pin.Stat()
	if err != nil {
		_ = pin.Close()
		_ = sub.Close()
		return err
	}
	id, ok := dirIDOf(info)
	if !ok {
		_ = pin.Close()
		_ = sub.Close()
		return errors.New("the stack directory has no identity on this platform")
	}
	t.pin, t.stack, t.ownID = pin, sub, &id
	return nil
}

// saveBackup copies the file to the operation directory. The source is opened
// through the pinned directory without following a link or blocking on a
// special file, and its metadata comes from that descriptor. The copy is
// bounded, synced and renamed into place, so a backup that exists is complete.
func (t *stackTxn) saveBackup(c *stackChange) (err error) {
	in, err := openPinnedFile(t.pin, c.Rel)
	if err != nil {
		return err
	}
	defer func() { _ = in.Close() }()
	info, err := in.Stat()
	if err != nil {
		return err
	}
	c.Mode = uint32(info.Mode().Perm())
	if st, ok := info.Sys().(*syscall.Stat_t); ok {
		c.HasOwner, c.UID, c.GID = true, st.Uid, st.Gid
	}
	final := filepath.Join(t.opDir, c.Backup)
	tmp := final + ".tmp"
	out, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	defer func() {
		if err != nil {
			_ = os.Remove(tmp)
		}
	}()
	limit := min(txnMaxBackupFile, txnMaxBackupTotal-t.bytes)
	n, err := io.Copy(out, io.LimitReader(in, limit+1))
	if err != nil {
		_ = out.Close()
		return err
	}
	if n > limit {
		_ = out.Close()
		if n > txnMaxBackupFile {
			return fmt.Errorf("%q is larger than the %d bytes a backup can hold", c.Rel, txnMaxBackupFile)
		}
		return fmt.Errorf("the files this update replaces are larger than the %d bytes one transaction can back up", txnMaxBackupTotal)
	}
	if err = txnFsync(out); err != nil {
		_ = out.Close()
		return err
	}
	if err = out.Close(); err != nil {
		return err
	}
	if err = txnRename(tmp, final); err != nil {
		return err
	}
	t.bytes += n
	return nil
}

// openPinnedFile opens rel below the pinned directory for reading without
// following a link in any component, including the last, and without blocking
// on a FIFO. It refuses anything but a regular file.
func openPinnedFile(pin *os.File, rel string) (*os.File, error) {
	dirfd := int(pin.Fd()) // #nosec G115 -- a descriptor fits an int.
	owned := false
	defer func() {
		if owned {
			_ = unix.Close(dirfd)
		}
	}()
	parts := strings.Split(filepath.Clean(rel), string(filepath.Separator))
	for _, comp := range parts[:len(parts)-1] {
		next, err := unix.Openat(dirfd, comp, pinOpenFlags, 0)
		if err != nil {
			return nil, fmt.Errorf("opening %q: %w", comp, err)
		}
		if owned {
			_ = unix.Close(dirfd)
		}
		dirfd, owned = next, true
	}
	fd, err := unix.Openat(dirfd, parts[len(parts)-1], unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, fmt.Errorf("opening %q: %w", rel, err)
	}
	f := os.NewFile(uintptr(fd), rel) // #nosec G115 -- a descriptor is not negative here.
	info, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, err
	}
	if !info.Mode().IsRegular() {
		_ = f.Close()
		return nil, fmt.Errorf("refusing non-regular file %q", rel)
	}
	return f, nil
}

// stageFile writes data to the change's journaled temp file.
func (t *stackTxn) stageFile(c stackChange, data []byte, mode os.FileMode) error {
	if err := mkdirRootedNoSymlinks(t.stack, filepath.Dir(c.Staged)); err != nil {
		return err
	}
	return stageNamedFile(t.stack, c.Staged, data, mode)
}

// replace moves the staged file onto the change's target in one rename.
func (t *stackTxn) replace(c stackChange) error {
	if err := t.stack.Rename(c.Staged, c.Rel); err != nil {
		return err
	}
	txnStep("applied", t.opDir)
	return nil
}

// removeFile takes rel out of the way, keeping it as a backup. A missing file
// is not an error, and a directory is refused: it can't be put back.
func (t *stackTxn) removeFile(rel string) error {
	first, err := t.begin([]txnFile{{rel: rel}})
	if err != nil {
		return err
	}
	if len(t.changes) == first {
		return nil
	}
	if err := t.stack.Remove(rel); err != nil {
		return err
	}
	txnStep("applied", t.opDir)
	return nil
}

// mark makes the commit decision durable: the changed directories are flushed,
// then the journal is rewritten as committed. Until it returns nil the
// transaction can still be rolled back, and after it a crash keeps the new
// files. A caller that can't proceed to launch rolls back, which turns the
// journal back into applying first.
func (t *stackTxn) mark() error {
	if t.root == nil || t.opDir == "" || t.marked {
		return nil
	}
	if err := syncAffected(t.root, t.stack, t.journal(txnApplying)); err != nil {
		return fmt.Errorf("syncing the stack: %w", err)
	}
	txnStep("synced", t.opDir)
	if err := t.writeJournal(txnCommitted); err != nil {
		// The rename may have gone through before the failure. Say applying
		// again so the transaction is still one.
		_ = t.writeJournal(txnApplying)
		return err
	}
	t.marked = true
	txnStep("committed", t.opDir)
	return nil
}

// discard drops the backups of a marked transaction and ends it.
func (t *stackTxn) discard() {
	if t.root == nil {
		return
	}
	if t.opDir != "" {
		if !t.marked {
			slog.Error("a compose transaction was discarded before it was marked committed, leaving its directory", "dir", applog.Sanitize(t.opDir))
		} else if err := retireOpDir(t.opDir); err != nil {
			slog.Error("could not remove a committed compose transaction's directory", "dir", applog.Sanitize(t.opDir), "error", applog.Sanitize(err.Error()))
		}
	}
	t.finish()
}

// commit keeps the new files and drops the backups. It returns an error, with
// the transaction still open, when the decision can't be made durable.
func (t *stackTxn) commit() error {
	if t.root == nil {
		return nil
	}
	if err := t.mark(); err != nil {
		return err
	}
	t.discard()
	return nil
}

// retireOpDir removes an operation directory. The journal goes first and is
// synced, so an interrupted removal leaves a directory with no journal, which
// recovery only deletes, and never a journal whose backups are gone.
func retireOpDir(opDir string) error {
	if err := os.Remove(filepath.Join(opDir, txnJournalName)); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	if err := syncDirPath(opDir); err != nil {
		return err
	}
	if err := os.RemoveAll(opDir); err != nil {
		return err
	}
	return syncDirPath(filepath.Dir(opDir))
}

// rollback puts every replaced or removed file back, removes the files and
// directories the transaction created, and drops the backups. When a file
// can't be put back, the operation directory stays for recovery to retry, and
// the stack takes no further compose operations until it has.
func (t *stackTxn) rollback() {
	if t.root == nil {
		return
	}
	if t.opDir == "" {
		t.finish()
		return
	}
	if t.marked {
		// The decision was durable but the launch didn't happen. Take it back
		// before undoing anything, so a crash part-way through the undo isn't
		// read as a committed update.
		if err := t.writeJournal(txnApplying); err != nil {
			slog.Error("could not take back a compose transaction's commit, the new files stay", "dir", applog.Sanitize(t.opDir), "error", applog.Sanitize(err.Error()))
			t.finish()
			return
		}
		t.marked = false
	}
	ok := undoTxn(t.root, t.stack, t.opDir, t.journal(txnApplying))
	if ok {
		txnStep("restored", t.opDir)
		if err := retireOpDir(t.opDir); err != nil {
			slog.Error("could not remove a rolled back compose transaction's directory", "dir", applog.Sanitize(t.opDir), "error", applog.Sanitize(err.Error()))
			ok = false
		}
	}
	if !ok {
		slog.Error("could not undo every change of a compose transaction, it will be retried before the stack's next operation", "dir", applog.Sanitize(t.opDir))
		t.cm.markTxnPending(t.own, t.opDir)
	}
	t.finish()
}

func (t *stackTxn) finish() {
	if t.stack != nil {
		_ = t.stack.Close()
	}
	if t.pin != nil {
		_ = t.pin.Close()
	}
	if t.lock != nil {
		_ = t.lock.Close()
	}
	_ = t.root.Close()
	*t = stackTxn{}
}

// undoTxn undoes the journal's changes newest first, then removes the temp
// files and directories the transaction created, and flushes what it touched.
// It reports whether all of that was done. Only the first Backed changes can
// have been applied. A file to remove that is already gone, and a temp file
// that was never created, are the only absences it accepts: a backup that is
// missing or a restore that can't be renamed fails it. Running it again over a
// half-undone transaction finishes the job. stack is nil when nothing was
// backed up.
func undoTxn(root, stack *os.Root, opDir string, j *txnJournal) bool {
	ok := true
	gone := func(err error) bool { return err == nil || errors.Is(err, fs.ErrNotExist) }
	if stack != nil {
		for i := j.Backed - 1; i >= 0; i-- {
			c := j.Changes[i]
			if c.Backup == "" {
				if err := stack.Remove(c.Rel); !gone(err) {
					ok = false
				}
				continue
			}
			if err := restoreBackup(stack, opDir, c); err != nil {
				slog.Error("restoring a compose stack file failed", "file", applog.Sanitize(c.Rel), "error", applog.Sanitize(err.Error()))
				ok = false
			}
		}
		for _, c := range j.Changes {
			for _, tmp := range []string{c.Staged, c.Restore} {
				if tmp != "" && !gone(stack.Remove(tmp)) {
					ok = false
				}
			}
		}
		for i := len(j.Dirs) - 1; i >= 0; i-- {
			_ = stack.Remove(j.Dirs[i]) // a directory the stack has since filled stays
		}
	}
	if !ok {
		return false
	}
	if j.OwnCreated {
		_ = root.Remove(j.Own)
	}
	if err := syncAffected(root, stack, j); err != nil {
		slog.Error("syncing a rolled back compose stack failed", "error", applog.Sanitize(err.Error()))
		return false
	}
	return true
}

// restoreBackup puts a saved file back over its path in one rename, through a
// restore temp file the journal names. The copy is streamed, the file keeps its
// owner and mode, and it is synced before the rename.
func restoreBackup(stack *os.Root, opDir string, c stackChange) error {
	src, err := os.Open(filepath.Join(opDir, c.Backup)) // #nosec G304 -- a backup the journal names, checked to be a plain name.
	if err != nil {
		return err
	}
	defer func() { _ = src.Close() }()
	// The name is the journal's own. A leftover from an earlier attempt goes.
	if err := stack.Remove(c.Restore); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	f, err := stack.OpenFile(c.Restore, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	fail := func(err error) error {
		_ = f.Close()
		_ = stack.Remove(c.Restore)
		return err
	}
	// Ownership first: changing it clears set-id bits the mode may then set.
	if c.HasOwner {
		if err := txnChown(f, int(c.UID), int(c.GID)); err != nil {
			slog.Warn("restoring a compose stack file's owner failed, keeping the agent's", "file", applog.Sanitize(c.Rel), "error", applog.Sanitize(err.Error()))
		}
	}
	if err := f.Chmod(os.FileMode(c.Mode)); err != nil {
		return fail(err)
	}
	n, err := io.Copy(f, io.LimitReader(src, txnMaxBackupFile+1))
	if err != nil {
		return fail(err)
	}
	if n > txnMaxBackupFile {
		return fail(fmt.Errorf("the backup of %q is larger than the %d bytes a backup can hold", c.Rel, txnMaxBackupFile))
	}
	if err := txnFsync(f); err != nil {
		return fail(err)
	}
	if err := f.Close(); err != nil {
		_ = stack.Remove(c.Restore)
		return err
	}
	if err := stack.Rename(c.Restore, c.Rel); err != nil {
		_ = stack.Remove(c.Restore)
		return err
	}
	return nil
}

// WithTxnDir keeps compose transaction journals and backups under
// <stateDir>/compose-txn and finishes any transaction a previous run left
// behind. Call it once, before serving requests. An empty stateDir keeps the
// default: backups in a temporary directory, no recovery.
func (cm *ComposeManager) WithTxnDir(stateDir string) *ComposeManager {
	if stateDir == "" {
		return cm
	}
	cm.txnDir = filepath.Join(stateDir, composeTxnDirName)
	cm.RecoverComposeTxns()
	return cm
}

// markTxnPending records that the transaction in opDir, for the stack at own,
// could not be rolled back, so the stack takes no operation until it has been.
func (cm *ComposeManager) markTxnPending(own, opDir string) {
	cm.txnMu.Lock()
	defer cm.txnMu.Unlock()
	if cm.txnPending == nil {
		cm.txnPending = map[string]string{}
	}
	cm.txnPending[own] = opDir
}

// checkTxnPending refuses an operation on a stack whose last transaction is
// still unresolved, after trying to finish it. Left alone, a later update's
// commit would be followed by a restart replaying the old journal over it.
func (cm *ComposeManager) checkTxnPending(stackDirKey string) error {
	cm.txnMu.Lock()
	pending := len(cm.txnPending)
	cm.txnMu.Unlock()
	if pending == 0 {
		return nil
	}
	base, err := canonicalStackLockPath(cm.stacksDir)
	if err != nil {
		return nil
	}
	own, err := filepath.Rel(base, stackDirKey)
	if err != nil {
		return nil
	}
	cm.txnMu.Lock()
	opDir, ok := cm.txnPending[own]
	cm.txnMu.Unlock()
	if !ok {
		return nil
	}
	if cm.recoverTxn(opDir) {
		cm.txnMu.Lock()
		delete(cm.txnPending, own)
		cm.txnMu.Unlock()
		return nil
	}
	return errors.New("an earlier update of this stack was interrupted and its previous files could not be restored yet; the stack takes no operation until they are")
}

// RecoverComposeTxns finishes the transactions an earlier run left in the
// transaction directory: one still applying is rolled back to the previous
// stack revision, one already committed is removed. A transaction for another
// stacks directory, or one a running agent holds, is left alone. It logs one
// line per transaction.
func (cm *ComposeManager) RecoverComposeTxns() {
	if cm.txnDir == "" {
		return
	}
	if err := checkTxnOverlap(cm.txnDir, cm.stacksDir); err != nil {
		slog.Error("compose transaction directory is not scanned", "dir", applog.Sanitize(cm.txnDir), "error", applog.Sanitize(err.Error()))
		return
	}
	d, err := os.Open(cm.txnDir) // #nosec G304 -- the configured transaction directory.
	if err != nil {
		if !errors.Is(err, fs.ErrNotExist) {
			slog.Error("reading the compose transaction directory", "dir", applog.Sanitize(cm.txnDir), "error", applog.Sanitize(err.Error()))
		}
		return
	}
	defer func() { _ = d.Close() }()
	for {
		entries, err := d.ReadDir(txnReadBatch)
		for _, e := range entries {
			name := e.Name()
			if e.IsDir() && (txnOpNameRe.MatchString(name) || txnTmpNameRe.MatchString(name)) {
				cm.recoverTxn(filepath.Join(cm.txnDir, name))
			}
		}
		if err != nil {
			if !errors.Is(err, io.EOF) {
				slog.Error("reading the compose transaction directory", "dir", applog.Sanitize(cm.txnDir), "error", applog.Sanitize(err.Error()))
			}
			return
		}
	}
}

// readJournal reads journal.json, refusing one larger than a transaction
// writes.
func readJournal(opDir string) ([]byte, error) {
	f, err := os.Open(filepath.Join(opDir, txnJournalName)) // #nosec G304 -- inside an operation directory.
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	data, err := io.ReadAll(io.LimitReader(f, txnMaxJournal+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > txnMaxJournal {
		return nil, errors.New("the journal is larger than a transaction writes")
	}
	return data, nil
}

// recoverTxn finishes one operation directory. It takes the directory's lock
// first, so a transaction a live agent is still applying is never touched, and
// reports whether the directory is gone.
func (cm *ComposeManager) recoverTxn(opDir string) bool {
	op := applog.Sanitize(filepath.Base(opDir))
	lock, err := lockOpDir(opDir)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return true
	case errors.Is(err, errTxnBusy):
		slog.Info("compose transaction belongs to a running update, left alone", "op", op)
		return false
	case err != nil:
		slog.Error("compose transaction can't be locked, left alone", "op", op, "error", applog.Sanitize(err.Error()))
		return false
	}
	defer func() { _ = lock.Close() }()

	data, err := readJournal(opDir)
	if errors.Is(err, fs.ErrNotExist) {
		// The journal is written before the first change, so nothing was
		// applied.
		if err := retireOpDir(opDir); err != nil {
			slog.Error("compose transaction had no journal and could not be discarded", "op", op, "error", applog.Sanitize(err.Error()))
			return false
		}
		slog.Info("compose transaction had no journal, discarded", "op", op)
		return true
	}
	if err != nil {
		slog.Error("compose transaction journal is unreadable, left alone", "op", op, "error", applog.Sanitize(err.Error()))
		return false
	}
	var j txnJournal
	if err := json.Unmarshal(data, &j); err != nil {
		slog.Error("compose transaction journal is not one this version can read, left alone", "op", op)
		return false
	}
	if err := j.validate(); err != nil {
		slog.Error("compose transaction journal is not one this version can use, left alone", "op", op, "error", applog.Sanitize(err.Error()))
		return false
	}
	current, err := filepath.Abs(cm.stacksDir)
	if err != nil || filepath.Clean(j.StacksDir) != current {
		slog.Warn("compose transaction belongs to another stacks directory, left alone", "op", op, "stacksDir", applog.Sanitize(j.StacksDir))
		return false
	}
	switch j.State {
	case txnCommitted:
		if err := retireOpDir(opDir); err != nil {
			slog.Error("compose transaction was committed but its backups could not be removed", "op", op, "error", applog.Sanitize(err.Error()))
			return false
		}
		slog.Info("compose transaction was committed, backups removed", "op", op)
		return true
	case txnApplying:
		if cm.rollbackInterrupted(opDir, op, &j) {
			return true
		}
		cm.markTxnPending(j.Own, opDir)
		return false
	default:
		slog.Error("compose transaction has an unknown state, left alone", "op", op, "state", applog.Sanitize(j.State))
		return false
	}
}

// rollbackInterrupted undoes an applying journal and removes its directory. It
// works through the stack directory the journal recorded, found without
// following a link and checked against the recorded device and inode; one that
// has been replaced is not touched.
func (cm *ComposeManager) rollbackInterrupted(opDir, op string, j *txnJournal) bool {
	root, err := os.OpenRoot(cm.stacksDir)
	if err != nil {
		slog.Error("compose transaction can't be rolled back, left alone", "op", op, "error", applog.Sanitize(err.Error()))
		return false
	}
	defer func() { _ = root.Close() }()
	var stack *os.Root
	if j.Backed > 0 {
		pin, sub, err := cm.openPinnedStack(root, j.Own)
		if errors.Is(err, fs.ErrNotExist) {
			// The stack directory is gone, so there is nothing to put back.
			slog.Warn("compose transaction's stack directory no longer exists, discarding it", "op", op)
			return cm.retire(opDir, op)
		}
		if err != nil {
			slog.Error("compose transaction's stack directory can't be opened, left alone", "op", op, "error", applog.Sanitize(err.Error()))
			return false
		}
		defer func() { _ = pin.Close() }()
		defer func() { _ = sub.Close() }()
		info, err := sub.Stat(".")
		if err != nil {
			slog.Error("compose transaction's stack directory can't be read, left alone", "op", op, "error", applog.Sanitize(err.Error()))
			return false
		}
		if id, ok := dirIDOf(info); !ok || id != *j.OwnID {
			slog.Error("compose transaction's stack directory is not the one it started in, left alone", "op", op)
			return false
		}
		stack = sub
	}
	if !undoTxn(root, stack, opDir, j) {
		slog.Error("compose transaction was only partly rolled back, left for the next attempt", "op", op)
		return false
	}
	if err := retireOpDir(opDir); err != nil {
		slog.Error("compose transaction was rolled back but its directory could not be removed", "op", op, "error", applog.Sanitize(err.Error()))
		return false
	}
	slog.Warn("compose transaction was interrupted, previous stack files restored", "op", op, "changes", len(j.Changes))
	return true
}

func (cm *ComposeManager) retire(opDir, op string) bool {
	if err := retireOpDir(opDir); err != nil {
		slog.Error("compose transaction could not be discarded", "op", op, "error", applog.Sanitize(err.Error()))
		return false
	}
	return true
}
