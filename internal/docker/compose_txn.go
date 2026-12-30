// SPDX-License-Identifier: MIT

package docker

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"unicode/utf8"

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
	// ownCreated is set when this transaction made the stack's own directory,
	// the leaf of its path: it didn't exist, and the mkdir that made it was this
	// transaction's (see createStack).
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
	// marked is set once the journal says committed. uncertain is set when a
	// marker write failed after its rename may have happened and the journal
	// could not be put back to a known state: the files and backups must stay
	// until recovery has read what the journal says.
	marked    bool
	uncertain bool
	// effective is the permission bits each staged temp file got, by its name,
	// as the filesystem reported them after the chmod. modesDirty is set while
	// one of them differs from the AppliedMode the journal holds, which has to
	// be corrected before the first rename.
	effective  map[string]uint32
	modesDirty bool
	// appliedDir is the directory of the change applied last, set once one was.
	// A change in another directory first syncs it (see orderApply).
	appliedDir string
	hasApplied bool
	// parentsSynced are the parents of the created directories already synced
	// at a switch, so each is synced once.
	parentsSynced map[string]bool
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
	// Hashed marks a change that records Applied. Applied is the hex SHA-256 of
	// the content the transaction writes to Rel, empty when it removes the file.
	// Both are journaled before the first file is touched, so recovery can tell
	// the transaction's own write from one made after it. A journal from before
	// they existed has neither, and recovery restores nothing it can't verify.
	Hashed  bool   `json:"hashed,omitempty"`
	Applied string `json:"applied,omitempty"`
	// AppliedSize is the length of the content Applied hashes, and BackupSize the
	// length of the backup. Recovery compares them with the length of the file it
	// finds before it hashes anything, so a file of any other length is known to
	// be someone else's without being read. nil in a journal from a build that
	// didn't record them, which recovery hashes as it always did.
	AppliedSize *int64 `json:"appliedSize,omitempty"`
	BackupSize  *int64 `json:"backupSize,omitempty"`
	// AppliedMode is the permission bits the file the transaction writes ended up
	// with, as the filesystem reported them after the chmod, as Mode is those of
	// the file it replaced. Recovery looks at them only when the file's content
	// is both the original's and the transaction's, a permission-only change.
	// nil in a journal that didn't record it, which compares content alone.
	AppliedMode *uint32 `json:"appliedMode,omitempty"`
}

const (
	txnJournalName    = "journal.json"
	txnJournalVersion = 2
	// txnSumPrefix starts the line under the journal's JSON (see sealJournal).
	txnSumPrefix = "sha256:"
	txnApplying  = "applying"
	txnCommitted = "committed"
	// txnRollingBack marks a journal whose live rollback has begun. It is made
	// durable before the first file is restored, so recovery finishes the
	// rollback instead of reading a stack with every file still applied as a
	// completed update.
	txnRollingBack = "rolling_back"
	// composeTxnDirName is the directory under the state directory that holds
	// one subdirectory per open transaction.
	composeTxnDirName = "compose-txn"
	// txnRetainedDirName is the directory beside it that keeps the operation
	// directories recovery could not settle safely: the journal and backups of an
	// interrupted update whose stack someone else changed, or whose journal can't
	// be checked. They are the only copy of the files the update replaced.
	txnRetainedDirName = "compose-txn-retained"
	// txnReadBatch is how many operation directories recovery lists at a time.
	txnReadBatch = 128
	// A transaction's temp file is txnTempPrefix, its kind and a stagingSuffix
	// (see tempName).
	txnTempPrefix  = ".portwing-"
	txnStagedKind  = ""
	txnRestoreKind = "r"
	// logSampleNames is how many changed files a recovery warning names, each
	// at most logNameBytes long, and the whole list at most logSampleBytes.
	logSampleNames = 8
	logNameBytes   = 256
	logSampleBytes = 2048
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
	// txnMaxRetained and txnMaxRetainedBytes bound the retained operation
	// directories, by count and by the bytes of the files in them. Past either,
	// directories are removed in the order pruneRetained gives.
	txnMaxRetained            = 16
	txnMaxRetainedBytes int64 = 512 << 20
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
	// txnBackupRe is the shape of the names backupName gives.
	txnBackupRe = regexp.MustCompile(`^[0-9]{4,}\.bak$`)

	txnStagedRe  = txnTempRe(txnStagedKind)
	txnRestoreRe = txnTempRe(txnRestoreKind)
)

// txnJournal is the JSON in journal.json: what a restart needs to undo an
// interrupted transaction. A checksum line follows it (see sealJournal).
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
	// Ordered says whoever wrote this changes and restores the files in an
	// order that leaves the start of Changes applied after a crash. v1.10.0
	// didn't write it: its rollback carried on past a failed restore.
	Ordered bool `json:"ordered,omitempty"`
}

var errTxnChecksum = errors.New("the journal's checksum doesn't match or is missing")

// sealJournal returns the journal file for the encoded journal: the JSON, then
// its checksum on a line of its own. The checksum catches damage that still
// reads as a journal. It is no defense against someone who can write the state
// directory, since they can recompute it. json.Marshal never writes a raw
// newline, so the first one in the file ends the JSON.
func sealJournal(data []byte) []byte {
	return fmt.Appendf(data, "\n%s%x\n", txnSumPrefix, sha256.Sum256(data))
}

// openJournal returns the JSON of a journal file that sealJournal wrote, byte
// for byte. Nothing in a file it refuses is to be used or logged.
func openJournal(file []byte) ([]byte, error) {
	data, _, _ := bytes.Cut(file, []byte{'\n'})
	// Clipped, so sealing copies instead of writing over file.
	if !bytes.Equal(file, sealJournal(slices.Clip(data))) {
		return nil, errTxnChecksum
	}
	return data, nil
}

// txnTempRe matches the base name tempName gives a temp file of kind.
func txnTempRe(kind string) *regexp.Regexp {
	return regexp.MustCompile(fmt.Sprintf(`^%s[0-9a-f]{%d}$`, regexp.QuoteMeta(txnTempPrefix+kind), 2*stagingSuffixBytes))
}

// validTemp reports whether name is empty, or a temp file beside rel with a
// base name that matches re.
func validTemp(name, rel string, re *regexp.Regexp) bool {
	return name == "" || (validRel(name) && filepath.Dir(name) == filepath.Dir(rel) && re.MatchString(filepath.Base(name)))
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
	// A transaction is planned once, and arms every change in one write.
	if j.Backed != 0 && j.Backed != len(j.Changes) {
		return errors.New("the backup count is out of range: a transaction backs up none or all of its changes")
	}
	if len(j.Changes) > txnMaxChanges || len(j.Dirs) > txnMaxDirs {
		return errors.New("the journal lists more entries than a transaction makes")
	}
	if j.Backed > 0 && j.OwnID == nil {
		return errors.New("the journal does not record the stack directory")
	}
	// Exact spellings: a case-sensitive volume takes two that differ only in
	// case.
	rels := make(map[string]bool, len(j.Changes))
	for i, c := range j.Changes {
		if rels[c.Rel] {
			return errors.New("a file is changed twice")
		}
		rels[c.Rel] = true
		if !validRel(c.Rel) {
			return errors.New("a changed file is not a path inside the stack directory")
		}
		if !validTemp(c.Staged, c.Rel, txnStagedRe) || !validTemp(c.Restore, c.Rel, txnRestoreRe) {
			return errors.New("a temp file is not named as this agent names one")
		}
		if (c.Backup == "") != (c.Restore == "") {
			return errors.New("a change has a backup or a restore file without the other")
		}
		if c.Backup != "" && c.Backup != backupName(i) {
			return errors.New("a backup is not named for its change")
		}
		if (c.AppliedSize != nil && *c.AppliedSize < 0) || (c.BackupSize != nil && *c.BackupSize < 0) {
			return errors.New("a recorded file size is negative")
		}
		if c.AppliedMode != nil && *c.AppliedMode > uint32(os.ModePerm) {
			return errors.New("a recorded file mode is not permission bits")
		}
	}
	for _, d := range j.Dirs {
		if !validRel(d) {
			return errors.New("a created directory is not a path inside the stack directory")
		}
	}
	if err := j.checkTempNames(); err != nil {
		return err
	}
	// The one removal a transaction plans is clear-env's. Recovery reads a
	// removal whose file is missing as applied, so any other is refused.
	for _, c := range j.Changes {
		if c.Staged == "" && c.Rel != ".env.drydock" {
			return errors.New("a change that stages nothing is not the removal of the env file")
		}
	}
	return nil
}

// checkTempNames refuses a temp name used twice, or one that is also a changed
// file's: a stack can hold an upload named like a temp file. A rollback unlinks
// every temp name, so it would take the stack's own file with it, on a
// case-insensitive volume under any spelling the stack locks fold together.
func (j *txnJournal) checkTempNames() error {
	rels := make(map[string]bool, len(j.Changes))
	for _, c := range j.Changes {
		rels[foldStackKey(c.Rel)] = true
	}
	temps := make(map[string]bool, 2*len(j.Changes))
	for _, c := range j.Changes {
		for _, tmp := range []string{c.Staged, c.Restore} {
			if tmp == "" {
				continue
			}
			key := foldStackKey(tmp)
			if rels[key] {
				return errors.New("a temp file is named as a changed file")
			}
			if temps[key] {
				return errors.New("a temp file is named twice")
			}
			temps[key] = true
		}
	}
	return nil
}

var errUnnamedBackup = errors.New("the operation directory holds a backup the journal does not name")

// checkBackups refuses a journal that leaves a backup in the operation
// directory op unnamed. A backup is only written once a journal naming it is
// durable, so an unnamed one means the journal has lost a change or its backup
// name, and acting on it could delete that copy. The journal must be valid.
func (j *txnJournal) checkBackups(op *os.File) error {
	for {
		entries, err := txnReadDirBatch(op, txnReadBatch)
		for _, e := range entries {
			name := e.Name()
			if !txnBackupRe.MatchString(name) {
				continue
			}
			n, perr := strconv.Atoi(strings.TrimSuffix(name, ".bak"))
			if perr != nil || n >= len(j.Changes) || j.Changes[n].Backup != name {
				return errUnnamedBackup
			}
		}
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
	}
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
	return checkDirOverlap("transaction", txnDir, stacksDir)
}

// checkRetainedOverlap is checkTxnOverlap for the retained directory: backups
// kept there would be in the build context of a stack, or a stacks directory in
// it would be taken for retained operation directories.
func checkRetainedOverlap(retained, stacksDir string) error {
	return checkDirOverlap("retained", retained, stacksDir)
}

var errTxnDirOverlap = errors.New("overlap")

func checkDirOverlap(label, dir, stacksDir string) error {
	if stacksDir == "" {
		return nil
	}
	resolved, err := canonicalStackLockPath(dir)
	if err != nil {
		return fmt.Errorf("resolving the %s directory: %w", label, err)
	}
	stacks, err := canonicalStackLockPath(stacksDir)
	if err != nil {
		return fmt.Errorf("resolving the stacks directory: %w", err)
	}
	if pathWithin(stacks, resolved) || pathWithin(resolved, stacks) {
		return fmt.Errorf("the %s directory %s and STACKS_DIR %s %w", label, resolved, stacks, errTxnDirOverlap)
	}
	return nil
}

// checkTempInsideStacks refuses when the temporary directory is inside the
// stacks directory, where a backup directory would be part of a build context.
func checkTempInsideStacks(stacksDir string) error {
	if stacksDir == "" {
		return nil
	}
	tmp, err := canonicalStackLockPath(os.TempDir())
	if err != nil {
		return fmt.Errorf("resolving the temporary directory: %w", err)
	}
	stacks, err := canonicalStackLockPath(stacksDir)
	if err != nil {
		return fmt.Errorf("resolving the stacks directory: %w", err)
	}
	if pathWithin(stacks, tmp) {
		return fmt.Errorf("the temporary directory %s is inside STACKS_DIR %s, so they overlap", tmp, stacks)
	}
	return nil
}

// ensureOpDir creates the operation directory. Under a configured state
// directory it is <state>/compose-txn/<id>, and when that can't be made, or
// made durable, the update is refused: a temporary directory would quietly give
// up the crash recovery the operator configured the state directory for. Only
// with no state directory is it a temporary directory, so the backups still
// stay out of the stack.
func (t *stackTxn) ensureOpDir() error {
	if t.opDir != "" {
		return nil
	}
	if t.base != "" {
		dir, lock, err := makeOpDir(t.base, t.stacksDir)
		if err != nil {
			return fmt.Errorf("the compose transaction directory %s is not usable: %w", t.base, err)
		}
		t.opDir, t.lock = dir, lock
		return nil
	}
	// The temporary directory is checked before anything is made in it, so a
	// crash can't leave an empty directory inside the stacks directory.
	if err := checkTempInsideStacks(t.stacksDir); err != nil {
		return fmt.Errorf("creating backup directory: %w", err)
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

// txnUnsynced holds directories this agent made whose entry in their parent it
// could not sync. A failed setup leaves them visible, so the next attempt finds
// them in place and would otherwise rely on a directory entry nothing has
// flushed: before a commit decision rests on them, each is synced again.
var txnUnsynced = struct {
	sync.Mutex
	dirs map[string]bool
}{dirs: map[string]bool{}}

func noteUnsynced(dirs ...string) {
	txnUnsynced.Lock()
	defer txnUnsynced.Unlock()
	for _, d := range dirs {
		txnUnsynced.dirs[d] = true
	}
}

func clearUnsynced(dir string) {
	txnUnsynced.Lock()
	defer txnUnsynced.Unlock()
	delete(txnUnsynced.dirs, dir)
}

// unsyncedWithin lists the unsynced directories that are path or above it,
// shallowest first.
func unsyncedWithin(path string) []string {
	txnUnsynced.Lock()
	defer txnUnsynced.Unlock()
	var out []string
	if len(txnUnsynced.dirs) == 0 {
		return out
	}
	folded := foldStackKey(path)
	for d := range txnUnsynced.dirs {
		// Folded like the stack lock, so a spelling the lock treats as the same
		// directory finds the entry another spelling recorded. The map keeps the
		// path as made: that is the one to sync.
		if pathWithin(foldStackKey(d), folded) {
			out = append(out, d)
		}
	}
	slices.Sort(out)
	return out
}

// mkdirAllDurable is os.MkdirAll that also syncs the parent of every directory
// it created, so a directory made for a journal or a first deployment is still
// there, with its entry, after a power loss. A directory an earlier attempt
// made and could not sync is synced again here, even though it exists now. An
// existing path is otherwise left alone.
func mkdirAllDurable(path string, perm os.FileMode) error {
	path = filepath.Clean(path)
	for _, dir := range unsyncedWithin(path) {
		if err := syncDirPath(filepath.Dir(dir)); err != nil {
			return err
		}
		clearUnsynced(dir)
	}
	var created []string
	for cur := path; ; cur = filepath.Dir(cur) {
		if _, err := os.Lstat(cur); err == nil {
			break
		}
		created = append(created, cur)
		if filepath.Dir(cur) == cur {
			break
		}
	}
	if err := os.MkdirAll(path, perm); err != nil {
		return err
	}
	for i, dir := range created {
		if err := syncDirPath(filepath.Dir(dir)); err != nil {
			noteUnsynced(created[i:]...)
			return err
		}
	}
	return nil
}

// makeOpDir creates and locks an operation directory under base. It is made
// under a name recovery ignores, locked, and only then renamed to its final
// name, so a recovery scan never sees an unlocked directory it could take for
// an abandoned one. The lock is held from before the rename until the caller
// closes it, so the published directory is never one a scan can lock.
func makeOpDir(base, stacksDir string) (string, *os.File, error) {
	if err := checkTxnOverlap(base, stacksDir); err != nil {
		return "", nil, err
	}
	if err := checkRetainedOverlap(filepath.Join(filepath.Dir(base), txnRetainedDirName), stacksDir); err != nil {
		return "", nil, err
	}
	// The state directory names compose-txn, and compose-txn names the
	// operation: each entry has to be durable before a journal in it is, the
	// state directory's own included when this is what created it. The
	// operation's own entry in compose-txn is synced once it is published,
	// below, which also flushes everything else compose-txn holds, so
	// compose-txn is not synced a second time before that.
	if err := mkdirAllDurable(base, 0o700); err != nil {
		return "", nil, err
	}
	if err := syncDirPath(filepath.Dir(base)); err != nil {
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
			// A scan can remove the name between the open and the lock, and
			// the lock then lands on a directory that is already unlinked. That
			// is a lost name, not an unusable state directory.
			if errors.Is(err, fs.ErrNotExist) {
				continue
			}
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

// syncDirFile flushes a directory's entries. Every caller needs the flush for
// ordering, so a filesystem that can't sync a directory (EINVAL, ENOTSUP) is an
// error, not a skip: without it nothing orders the stack's renames, the
// decision marker and the removal of the backups across a power loss.
func syncDirFile(f *os.File) error {
	return txnFsync(f)
}

// syncDirPath opens the directory as a directory without blocking, so a FIFO or
// a device in its place is an error and not a hang. The final component may be
// a link: the state directory is the operator's path and can be one.
func syncDirPath(dir string) error {
	d, err := os.OpenFile(dir, os.O_RDONLY|syscall.O_DIRECTORY|syscall.O_NONBLOCK, 0) // #nosec G304 -- a transaction or state directory.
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
	d, err := r.OpenFile(dir, os.O_RDONLY|syscall.O_DIRECTORY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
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
// in. With ancestors, every directory above those down to the stack's own is
// listed too, for a restore that had to make a missing parent again.
func affectedDirs(j *txnJournal, ancestors bool) []string {
	set := map[string]bool{}
	add := func(d string) {
		set[d] = true
		for ancestors && d != "." {
			d = filepath.Dir(d)
			set[d] = true
		}
	}
	for _, c := range j.Changes {
		add(filepath.Dir(c.Rel))
	}
	for _, d := range j.Dirs {
		add(d)
		add(filepath.Dir(d))
	}
	dirs := make([]string, 0, len(set))
	for d := range set {
		dirs = append(dirs, d)
	}
	slices.Sort(dirs)
	return dirs
}

// syncAffected flushes every directory the transaction changed, and the stack's
// own entry when the transaction created it. pin is the pinned stack
// directory, nil when nothing was backed up. The directories above a stack the
// transaction created were synced when they were made (see createStack). The
// own entry is reached through the verified stack descriptor or the pinned
// parent, never through a path (see syncOwnEntry).
func syncAffected(stacksDir string, pin *os.File, j *txnJournal, ancestors bool) error {
	if pin != nil {
		for _, d := range affectedDirs(j, ancestors) {
			if err := syncPinnedDir(pin, d); err != nil {
				return err
			}
		}
	}
	if j.OwnCreated {
		return syncOwnEntry(stacksDir, j.Own, pin)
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
		Ordered:    true,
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
	_, err := t.writeJournalState(state)
	return err
}

// writeJournalState is writeJournal that also reports whether the rename went
// through. After a failure with renamed set, journal.json already holds the
// new state in the directory, durable or not; without it the previous journal
// is still the one on disk.
func (t *stackTxn) writeJournalState(state string) (renamed bool, err error) {
	if err := t.ensureOpDir(); err != nil {
		return false, err
	}
	data, err := t.encodeJournal(state)
	if err != nil {
		return false, err
	}
	renamed, err = writeFileDurably(filepath.Join(t.opDir, txnJournalName), data, 0o600)
	if err != nil {
		return renamed, fmt.Errorf("writing the transaction journal: %w", err)
	}
	return true, nil
}

// encodeJournal is the journal file for the given state. It refuses one larger
// than a transaction may write, which recovery would refuse to read back.
func (t *stackTxn) encodeJournal(state string) ([]byte, error) {
	data, err := json.Marshal(t.journal(state))
	if err != nil {
		return nil, err
	}
	data = sealJournal(data)
	if int64(len(data)) > txnMaxJournal {
		return nil, fmt.Errorf("the update changes too many files for one transaction (%d changes, %d directories)", len(t.changes), len(t.dirs))
	}
	return data, nil
}

// writeFileDurably writes data to path through a temp file in the same
// directory: fsync, rename, then fsync the directory. renamed reports whether
// the rename happened, so a caller can tell a failure that left the old file
// from one that may have left the new.
func writeFileDurably(path string, data []byte, mode os.FileMode) (renamed bool, err error) {
	dir, err := os.OpenRoot(filepath.Dir(path))
	if err != nil {
		return false, err
	}
	defer func() { _ = dir.Close() }()
	tmp := path + ".tmp"
	f, err := dir.OpenFile(filepath.Base(tmp), os.O_WRONLY|os.O_CREATE|os.O_TRUNC, mode)
	if err != nil {
		return false, err
	}
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		_ = os.Remove(tmp)
		return false, err
	}
	if err := txnFsync(f); err != nil {
		_ = f.Close()
		_ = os.Remove(tmp)
		return false, err
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(tmp)
		return false, err
	}
	if err := txnRename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return false, err
	}
	return true, syncDirPath(filepath.Dir(path))
}

func backupName(n int) string {
	return fmt.Sprintf("%04d.bak", n)
}

// txnFile is one file of a transaction, relative to the stack directory. A
// staged file gets new content, and one that isn't is removed.
type txnFile struct {
	rel    string
	staged bool
	// data is the content a staged file gets. Its hash is journaled with the
	// plan.
	data []byte
	// mode is the permission bits a staged file gets, journaled with the plan.
	// Zero means the caller doesn't say, and no mode is journaled.
	mode os.FileMode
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
		c := stackChange{Rel: f.rel, Hashed: true}
		if f.staged {
			sum := sha256.Sum256(f.data)
			c.Applied = hex.EncodeToString(sum[:])
			size := int64(len(f.data))
			c.AppliedSize = &size
			if perm := uint32(f.mode.Perm()); perm != 0 {
				c.AppliedMode = &perm
			}
		}
		info, err := t.root.Lstat(filepath.Join(t.own, f.rel))
		if err == nil {
			if info.IsDir() {
				return fmt.Errorf("%q is a directory, not a file", f.rel)
			}
			if !info.Mode().IsRegular() {
				return fmt.Errorf("refusing non-regular file %q", f.rel)
			}
			c.Backup = backupName(len(t.changes))
			if c.Restore, err = t.tempName(f.rel, txnRestoreKind); err != nil {
				return err
			}
		} else if errors.Is(err, fs.ErrNotExist) {
			if !f.staged {
				continue
			}
		} else {
			return fmt.Errorf("checking %q: %w", f.rel, err)
		}
		if f.staged {
			if c.Staged, err = t.tempName(f.rel, txnStagedKind); err != nil {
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

// tempName picks a temp file name beside rel that doesn't exist. The name is
// short and random whatever rel is called: a name built on the target's would
// be too long for a target near the filesystem's limit, and could never be
// created. Only a lookup that says the name is absent counts as free.
func (t *stackTxn) tempName(rel, kind string) (string, error) {
	dir := filepath.Dir(rel)
	for range 8 {
		name := filepath.Join(dir, txnTempPrefix+kind+stagingSuffix())
		_, err := t.root.Lstat(filepath.Join(t.own, name))
		if errors.Is(err, fs.ErrNotExist) {
			return name, nil
		}
		if err != nil {
			return "", fmt.Errorf("checking a temp file for %q: %w", rel, err)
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
	// The records that will decide the update, with every backup's metadata in
	// them, have to fit as well: committed is written after Compose has started,
	// and rolling_back before a rollback restores its first file, when a refusal
	// could no longer undo anything. rolling_back is the longest state name, so
	// what fits it fits the others. Checking it here refuses the update before
	// the first file is staged.
	if _, err := t.encodeJournal(txnRollingBack); err != nil {
		t.backed = prev
		return err
	}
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
	if err := t.resyncCreated(); err != nil {
		return err
	}
	if t.ownCreated {
		if err := t.createStack(); err != nil {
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
	if t.ownCreated {
		// The directory exists from here on, so its identity goes into the
		// journal before anything else does: rollback removes a directory only
		// when it is this one.
		if err := t.writeJournal(txnApplying); err != nil {
			return err
		}
		txnStep("pinned", t.opDir)
	}
	return nil
}

// resyncCreated syncs, again, the entry of every directory on the way to the
// stack that an earlier attempt of this agent made and could not sync: it
// exists now, so nothing else would flush it before the commit decision rests
// on it.
func (t *stackTxn) resyncCreated() error {
	abs := filepath.Join(t.stacksDir, t.own)
	for _, dir := range unsyncedWithin(abs) {
		rel, err := filepath.Rel(t.stacksDir, dir)
		if err != nil || !validRel(rel) {
			continue
		}
		if err := syncRootDir(t.root, filepath.Dir(rel)); err != nil {
			return err
		}
		clearUnsynced(dir)
	}
	return nil
}

// createStack makes the stack's directory and any of its ancestors that don't
// exist, and syncs the parent of each one it made, up to the first directory
// that was already there. The journal's commit marker must not be able to
// outlive the path to the deployed stack. Whether the transaction made the
// stack's own directory is what the mkdir says, not what an earlier look did: a
// directory that appeared in between is not the transaction's to remove.
func (t *stackTxn) createStack() error {
	created, err := mkdirRootedTracked(t.root, t.own)
	abs := make([]string, len(created))
	for i, dir := range created {
		abs[i] = filepath.Join(t.stacksDir, dir)
	}
	t.ownCreated = slices.Contains(created, t.own)
	if err != nil {
		noteUnsynced(abs...)
		return err
	}
	for i, dir := range created {
		if err := syncRootDir(t.root, filepath.Dir(dir)); err != nil {
			noteUnsynced(abs[i:]...)
			return err
		}
	}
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
	dir, err := os.OpenRoot(t.opDir)
	if err != nil {
		return err
	}
	defer func() { _ = dir.Close() }()
	final := filepath.Join(t.opDir, c.Backup)
	tmp := final + ".tmp"
	out, err := dir.OpenFile(c.Backup+".tmp", os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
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
	c.BackupSize = &n
	return nil
}

// errNotRegular is what openPinnedFile wraps when rel is there but is not a
// regular file (a directory, a FIFO, a device).
var errNotRegular = errors.New("not a regular file")

// errUnconfirmed is what openPinnedFile wraps when it can't say what rel is: a
// stat of the opened descriptor failed, or an open reported a special file that
// a stat of the name then did not confirm. Nothing is known of the file, so
// recovery is retried, not decided.
var errUnconfirmed = errors.New("the file could not be identified")

// txnFstat is the stat of an opened file, a variable so tests can fail it.
var txnFstat = func(f *os.File) (fs.FileInfo, error) { return f.Stat() }

// txnOpenLast opens the last component of a journaled file below its parent
// directory descriptor, a variable so tests can make it report ENXIO.
var txnOpenLast = unix.Openat

// txnFstatat is the stat of a name below a directory descriptor without
// following a link, a variable so tests can fail it.
var txnFstatat = func(dirfd int, name string, st *unix.Stat_t) error {
	return unix.Fstatat(dirfd, name, st, unix.AT_SYMLINK_NOFOLLOW)
}

// confirmSpecial says what an open that failed with ENXIO means. A socket, or a
// device with nothing behind it, can't be opened for reading without blocking,
// and that is the only thing ENXIO is taken for: the name is stat'ed, without
// following a link, below the pinned directory, and only a socket, FIFO or
// device is a file nobody journaled. Anything else, a failed stat included,
// is an error that leaves the journal pending.
func confirmSpecial(dirfd int, name, rel string, openErr error) error {
	var st unix.Stat_t
	if err := txnFstatat(dirfd, name, &st); err != nil {
		return fmt.Errorf("opening %q: %w: %w", rel, errUnconfirmed, err)
	}
	switch st.Mode & unix.S_IFMT {
	case unix.S_IFSOCK, unix.S_IFIFO, unix.S_IFCHR, unix.S_IFBLK:
		return fmt.Errorf("refusing special file %q: %w", rel, errNotRegular)
	}
	return fmt.Errorf("opening %q: %w: %w", rel, errUnconfirmed, openErr)
}

// txnOpenPinned is openPinnedFile, a variable so tests can fail an open with an
// error recovery has no rule for.
var txnOpenPinned = openPinnedFile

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
	last := parts[len(parts)-1]
	fd, err := txnOpenLast(dirfd, last, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if errors.Is(err, unix.ENXIO) {
		return nil, confirmSpecial(dirfd, last, rel, err)
	}
	if err != nil {
		return nil, fmt.Errorf("opening %q: %w", rel, err)
	}
	f := os.NewFile(uintptr(fd), rel) // #nosec G115 -- a descriptor is not negative here.
	info, err := txnFstat(f)
	if err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("statting %q: %w: %w", rel, errUnconfirmed, err)
	}
	if !info.Mode().IsRegular() {
		_ = f.Close()
		return nil, fmt.Errorf("refusing non-regular file %q: %w", rel, errNotRegular)
	}
	return f, nil
}

// stageFile writes data to the change's journaled temp file and notes the
// permission bits the file ended up with, which replace journals before the
// first rename when they are not the ones the plan asked for.
func (t *stackTxn) stageFile(c stackChange, data []byte, mode os.FileMode) error {
	if err := mkdirRootedNoSymlinks(t.stack, filepath.Dir(c.Staged)); err != nil {
		return err
	}
	got, err := stageNamedFile(t.stack, c.Staged, data, mode)
	if err != nil {
		return err
	}
	if t.effective == nil {
		t.effective = map[string]uint32{}
	}
	perm := uint32(got.Perm())
	t.effective[c.Staged] = perm
	if c.AppliedMode != nil && *c.AppliedMode != perm {
		t.modesDirty = true
	}
	return nil
}

// recordEffectiveModes puts the permission bits the staged files really have
// into the changes and writes the journal again, durably. A filesystem that
// doesn't keep a chmod (CIFS, FUSE) gives the file other bits than the plan
// asked for, and recovery compares what it finds with what the journal says the
// transaction wrote.
func (t *stackTxn) recordEffectiveModes() error {
	for i := range t.changes {
		c := &t.changes[i]
		if perm, ok := t.effective[c.Staged]; ok && c.Staged != "" && c.AppliedMode != nil {
			c.AppliedMode = &perm
		}
	}
	if err := t.writeJournal(txnApplying); err != nil {
		return err
	}
	t.modesDirty = false
	return nil
}

// orderApply makes the order the changes are applied in durable across a power
// loss. Directory entries of different directories reach the disk in no
// promised order, so a later rename could persist while an earlier one in
// another directory is lost, a hole that no workload write explains and that
// recovery would read as someone else's edit. Before a change in a directory
// other than the last applied change's, that directory is synced: one sync per
// switch, and the run of changes in the last directory is synced by prepare.
// Nothing is synced for a transaction with no recovery (no operation
// directory).
func (t *stackTxn) orderApply(rel string) error {
	dir := filepath.Dir(rel)
	prev, had := t.appliedDir, t.hasApplied
	if had && prev != dir && t.pin != nil && t.opDir != "" && !t.marked {
		if err := syncPinnedDir(t.pin, prev); err != nil {
			return fmt.Errorf("syncing the stack: %w", err)
		}
		if err := t.syncCreatedParents(prev, dir); err != nil {
			return fmt.Errorf("syncing the stack: %w", err)
		}
	}
	t.appliedDir, t.hasApplied = dir, true
	return nil
}

// syncCreatedParents syncs the parent of every directory the transaction
// created, once, deepest first, up to the stack's own directory. The directory
// a change was applied in is synced at a switch, but a directory the update
// made has its own entry in its parent, which that sync doesn't cover: a power
// loss could keep a later change and lose the directory, and the earlier change
// in it. synced is the directory the switch just synced. A parent that is the
// directory of the change about to be applied waits: it is synced when the
// update moves on from it, and entries of one directory reach the disk in the
// order they were made.
func (t *stackTxn) syncCreatedParents(synced, next string) error {
	for i := len(t.dirs) - 1; i >= 0; i-- {
		parent := filepath.Dir(t.dirs[i])
		if t.parentsSynced[parent] || parent == next {
			continue
		}
		if parent != synced {
			if err := syncPinnedDir(t.pin, parent); err != nil {
				return err
			}
		}
		if t.parentsSynced == nil {
			t.parentsSynced = map[string]bool{}
		}
		t.parentsSynced[parent] = true
	}
	return nil
}

// replace moves the staged file onto the change's target in one rename.
func (t *stackTxn) replace(c stackChange) error {
	if t.modesDirty {
		if err := t.recordEffectiveModes(); err != nil {
			return err
		}
	}
	if err := t.orderApply(c.Rel); err != nil {
		return err
	}
	if err := t.stack.Rename(c.Staged, c.Rel); err != nil {
		return err
	}
	txnStep("applied", t.opDir)
	return nil
}

// unlink removes the change's file once its backup is journaled.
func (t *stackTxn) unlink(c stackChange) error {
	if err := t.orderApply(c.Rel); err != nil {
		return err
	}
	if err := t.stack.Remove(c.Rel); err != nil {
		return err
	}
	txnStep("applied", t.opDir)
	return nil
}

// prepare flushes every directory the transaction changed, so the launch sees,
// and a later commit decision rests on, files whose names are on disk. It
// writes nothing that gives up the backups: a launch that doesn't happen, or a
// crash before it, still rolls back.
func (t *stackTxn) prepare() error {
	if t.root == nil || t.opDir == "" || t.marked {
		return nil
	}
	if err := syncAffected(t.stacksDir, t.pin, t.journal(txnApplying), false); err != nil {
		return fmt.Errorf("syncing the stack: %w", err)
	}
	txnStep("synced", t.opDir)
	return nil
}

// promote makes the commit decision durable by rewriting the journal as
// committed. Until it returns nil the transaction can still be rolled back,
// and after it a crash keeps the new files.
//
// A marker write that fails before its rename leaves the journal applying. One
// that fails after it may have left committed on disk, so it is taken back by
// writing applying again, and only when that write is durable is the
// transaction an ordinary applying one. Until then it is uncertain: rollback
// keeps the files and backups and leaves the decision to recovery, which reads
// what the journal says.
func (t *stackTxn) promote() error {
	if t.root == nil || t.opDir == "" || t.marked {
		return nil
	}
	txnStep("promote", t.opDir)
	renamed, err := t.writeJournalState(txnCommitted)
	if err == nil {
		t.marked = true
		txnStep("committed", t.opDir)
		return nil
	}
	if !renamed {
		return err
	}
	t.uncertain = true
	if _, demoted := t.writeJournalState(txnApplying); demoted == nil {
		t.uncertain = false
	}
	return err
}

// mark prepares and promotes: the commit decision for an update that has no
// process to launch.
func (t *stackTxn) mark() error {
	if err := t.prepare(); err != nil {
		return err
	}
	return t.promote()
}

// launched is called once the process the files were applied for is running,
// and ends the transaction. The journal was applying through the start, so a
// crash anywhere before promote has returned, whether before the process
// started or after, rolls back on the next start: Compose may already have
// been started against the new files, and the next deploy of the stack brings
// it back in line. When the decision can't be made durable the process is
// already running on the new files, so they stay: the transaction is left for
// recovery, which reads the journal, and the stack takes no operation until it
// has.
func (t *stackTxn) launched() error {
	if t.root == nil {
		return nil
	}
	if err := t.promote(); err != nil {
		t.abandon(err)
		return err
	}
	t.discard()
	return nil
}

// abandon ends the transaction without touching the stack, leaving its
// operation directory for recovery.
func (t *stackTxn) abandon(cause error) {
	if t.root == nil {
		return
	}
	slog.Error("could not record a started compose update as committed, its files stay and the stack is held until recovery has read the journal", "dir", applog.Sanitize(t.opDir), "error", boundLog(cause.Error(), logSampleBytes))
	if t.opDir != "" {
		t.cm.markTxnPending(t.own, t.opDir)
	}
	t.finish()
}

// discard drops the backups of a marked transaction and ends it.
func (t *stackTxn) discard() {
	if t.root == nil {
		return
	}
	if t.opDir != "" {
		if !t.marked {
			slog.Error("a compose transaction was discarded before it was marked committed, leaving its directory", "dir", applog.Sanitize(t.opDir))
		} else if _, err := t.cm.retireOp(t.opDir); err != nil {
			slog.Error("could not remove a committed compose transaction's directory", "dir", applog.Sanitize(t.opDir), "error", boundLog(err.Error(), logSampleBytes))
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
// recovery only deletes, and never a journal whose backups are gone. The
// removal of the directory itself is not synced: a power loss that brings the
// name back brings back a directory with no journal, which is that same
// interrupted removal, and the sync would cost one fsync per transaction (and
// one per leftover directory at startup) for nothing recovery relies on.
//
// A directory that holds kept copies (see keepAside) is never removed, whoever
// asks: they can be the only copy of a file a workload saved, and the journal
// and backups are the evidence of which file they belong to. Such a directory is
// retained instead, as recovery retains one it could not settle, so no caller
// can lose a kept copy. The retained directory is the transaction directory's
// sibling, the one every other path retains into.
//
// It reports whether the directory was retained rather than removed. A caller
// that logs a removal does so only when retained is false: retaining has
// logged its own warning.
func retireOpDir(opDir string) (retained bool, err error) {
	return (*ComposeManager)(nil).retireOp(opDir)
}

// retireOp is retireOpDir with kept-copy retention under cm's scan lock
// budget (see retainOpTo). A nil cm retains without a budget.
func (cm *ComposeManager) retireOp(opDir string) (retained bool, err error) {
	has, err := opDirHasKeptCopies(opDir)
	if err != nil {
		return false, fmt.Errorf("looking for kept copies before removing an operation directory: %w", err)
	}
	if has {
		return true, cm.retainKeptOpDir(opDir)
	}
	if err := os.Remove(filepath.Join(opDir, txnJournalName)); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return false, err
	}
	if err := syncDirPath(opDir); err != nil {
		return false, err
	}
	return false, os.RemoveAll(opDir)
}

// retainKeptOpDir moves an operation directory that holds kept copies into the
// retained directory, with a warning naming its stack. An error means it is
// still where it was.
func (cm *ComposeManager) retainKeptOpDir(opDir string) error {
	op := filepath.Base(opDir)
	if cm != nil && cm.txnDir == "" {
		leftInPlace(opDir)
		return nil
	}
	retained := filepath.Join(filepath.Dir(filepath.Dir(opDir)), txnRetainedDirName)
	stack, stacksDir := "", ""
	if file, err := txnReadJournal(opDir); err == nil {
		var j txnJournal
		if data, err := openJournal(file); err == nil && json.Unmarshal(data, &j) == nil {
			stack, stacksDir = j.Own, j.StacksDir
		}
	}
	if stacksDir != "" {
		if err := checkRetainedOverlap(retained, stacksDir); err != nil {
			return err
		}
	}
	dest, err := cm.retainOpTo(opDir, retained)
	if err != nil {
		return fmt.Errorf("retaining an operation directory that holds kept copies: %w", err)
	}
	slog.Warn("a compose transaction directory holds kept copies of displaced stack files, so it was retained instead of removed",
		"op", applog.Sanitize(op), "stack", boundLog(stack, logNameBytes), "retained", applog.Sanitize(dest))
	return nil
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
	// The intent to restore is made durable before the first file is touched. It
	// also takes back a commit decision that may be on disk, so a crash
	// part-way through the undo isn't read as a committed update, and it keeps a
	// stack whose files are all still applied from being read as a completed
	// update. When it can't be written the files and backups stay, and recovery
	// decides from whatever the journal says.
	unmarked := false
	if err := t.writeJournal(txnRollingBack); err != nil {
		if t.marked || t.uncertain {
			// A committed marker may be on disk and could not be taken back, so
			// a restore that stopped part-way would be read as a finished update.
			slog.Error("could not record a compose transaction's rollback, its files and backups stay for recovery", "dir", applog.Sanitize(t.opDir), "error", boundLog(err.Error(), logSampleBytes))
			t.cm.markTxnPending(t.own, t.opDir)
			t.finish()
			return
		}
		// The journal still reads applying (or rolling_back, if the rename went
		// through), and no commit decision is on disk, so restoring now is
		// safe. Under an applying journal recovery only finishes a mix whose
		// applied files are the start of the update's order, so this restore
		// stops at its first failure, which keeps it that way. One that
		// completes is retired below. Every file goes through the displacer,
		// so a save made meanwhile is kept.
		unmarked = true
		slog.Warn("could not record a compose transaction's rollback, restoring its files anyway", "dir", applog.Sanitize(t.opDir), "error", boundLog(err.Error(), logSampleBytes))
	}
	t.marked, t.uncertain = false, false
	ok, out := undoTxnKeep(t.pin, t.opDir, t.journal(txnRollingBack), false, nil, t.base != "", unmarked)
	if ok {
		txnStep("restored", t.opDir)
		if out.keep {
			// A displaced copy was kept beside an absent name: it can be the
			// only copy of the file the update replaced, and the backups are
			// the other evidence of it. The operation directory is retained
			// the way recovery retains one, not retired.
			retained, err := t.cm.retainKept(t.opDir)
			if err != nil {
				slog.Error("a rolled back compose transaction kept a displaced file but its directory could not be moved aside, the journal stays pending", "dir", applog.Sanitize(t.opDir), "error", boundLog(err.Error(), logSampleBytes))
				ok = false
			} else {
				slog.Warn("a compose transaction was rolled back and a displaced file was kept, its journal and backups are retained", "dir", applog.Sanitize(t.opDir), "retained", applog.Sanitize(retained))
			}
		} else if _, err := t.cm.retireOp(t.opDir); err != nil {
			slog.Error("could not remove a rolled back compose transaction's directory", "dir", applog.Sanitize(t.opDir), "error", boundLog(err.Error(), logSampleBytes))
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
// missing, a restore that can't be renamed or a directory on the way that has
// been replaced by a link fails it. Running it again over a half-undone
// transaction finishes the job.
//
// pin is the pinned stack directory, nil when nothing was backed up. Every
// file operation goes through a parent opened below it without following a
// link, so a component a workload has redirected, within the stack or out of
// it, stops the undo and leaves the journal in place.
//
// verify is set for recovery, which may run long after the update: the stack
// is then decided as a whole, see planRecovery. The stack lock only serializes
// Portwing operations. A save by an external writer after inspection can still
// be overwritten by the restore. A live rollback undoes every change.
func undoTxn(pin *os.File, opDir string, j *txnJournal, verify bool) bool {
	ok, _ := undoTxnKeep(pin, opDir, j, verify, nil, false, false)
	return ok
}

// undoOutcome is what an undo did with the stack, for the caller to decide
// whether the operation directory stays and to say what happened.
type undoOutcome struct {
	// keep holds the operation directory back: its journal and backups stay.
	keep bool
	// unchecked says nothing was restored because the stack's files couldn't be
	// told from someone else's work (a file in neither state) or couldn't be
	// checked (a journal without hashes).
	unchecked bool
	// restored says at least one file was put back or removed.
	restored bool
	// blocked says the undo gave up before restoring the stack and has logged
	// why, with the operation id, so the caller adds nothing.
	blocked bool
}

// undoTxnKeep is undoTxn that also reports what it did. keep is set when the
// undo is unchecked, so the backups may be the only copy of an operator's file,
// or when a displaced copy was kept. The caller then keeps the operation
// directory instead of deleting it.
//
// gate is set for the recovery of an applying journal. It is asked once, when
// the stack is at the applied revision and the recovery would keep it, and
// returns nil to keep the files, a *composeInputError to restore them instead,
// and any other error to leave the journal pending.
func undoTxnKeep(pin *os.File, opDir string, j *txnJournal, verify bool, gate func() error, retainable, stopOnFailure bool) (ok bool, out undoOutcome) {
	ok = true
	op := applog.Sanitize(filepath.Base(opDir))
	gone := func(err error) bool { return err == nil || errors.Is(err, fs.ErrNotExist) }
	if pin != nil {
		var plan recoveryPlan
		d := newDisplacer(pin, opDir, j)
		d.retainable = retainable
		if verify {
			// A crash between a move aside and the restore leaves the file
			// absent with its entry beside it: put it back, so the stack is
			// classified as it was.
			if !d.restoreStranded() {
				return false, undoOutcome{blocked: true}
			}
			var err error
			if plan, err = planRecovery(pin, opDir, j); err != nil {
				slog.Error("reading a compose stack file before restoring it failed, the journal stays pending", "op", op, "stack", boundLog(j.Own, logNameBytes), "error", boundLog(err.Error(), logSampleBytes))
				return false, undoOutcome{blocked: true}
			}
			d.known = plan.known
			out.unchecked = plan.unverified || len(plan.changed) > 0
			out.keep = out.unchecked
			if len(plan.changed) > 0 {
				warnChangedSince(j.Own, plan.changed)
			} else if plan.forward && gate != nil {
				if err := gate(); err != nil {
					var refused *composeInputError
					if !errors.As(err, &refused) {
						slog.Error("the compose input guard could not check an interrupted update's files, the journal stays pending", "op", op, "stack", boundLog(j.Own, logNameBytes), "error", boundLog(err.Error(), logNameBytes))
						return false, undoOutcome{blocked: true}
					}
					slog.Warn("compose stack files restored: the interrupted update's revision is refused by the compose input guard", "stack", boundLog(j.Own, logNameBytes), "reason", boundLog(refused.Error(), logNameBytes))
					plan.undo, plan.forward = plan.forwardUndo, false
				}
			}
			if plan.forward {
				slog.Warn("compose stack files are at the interrupted update's revision, kept as they are; the containers may need a redeploy", "stack", boundLog(j.Own, logNameBytes))
			}
			// The first file of an applying journal is about to be restored. The
			// journal says rolling_back first, durably, so a recovery that is
			// cut off part-way (or that fails one file and goes on, leaving a
			// hole) is read as the restore it was and not as an update that
			// someone else has since rewritten. When it can't be written nothing
			// is restored and the journal stays pending.
			if j.State == txnApplying && slices.Contains(plan.undo, true) {
				if err := persistRollingBack(opDir, j); err != nil {
					slog.Error("the journal of an interrupted update could not be marked rolling back, nothing is restored and the journal stays pending", "op", op, "stack", boundLog(j.Own, logNameBytes), "error", boundLog(err.Error(), logSampleBytes))
					return false, undoOutcome{blocked: true}
				}
				j.State = txnRollingBack
			}
		}
		// The restores are applied in reverse order, and each directory's
		// entries are synced before the restore of a file in another one, for
		// the reason the update's renames are (see orderApply).
		restoredDir := ""
		for i := j.Backed - 1; i >= 0 && (ok || !stopOnFailure); i-- {
			c := j.Changes[i]
			if verify && !plan.undo[i] {
				continue
			}
			if dir := filepath.Dir(c.Rel); out.restored && restoredDir != dir {
				if err := syncPinnedDir(pin, restoredDir); err != nil {
					slog.Error("syncing a compose stack directory between restores failed", "dir", boundLog(restoredDir, logNameBytes), "error", boundLog(err.Error(), logSampleBytes))
					ok = false
					if stopOnFailure {
						break
					}
				}
			}
			restoredDir, out.restored = filepath.Dir(c.Rel), true
			if c.Backup == "" {
				if err := d.remove(i, c); !gone(err) {
					slog.Error("removing a compose stack file failed", "file", boundLog(c.Rel, logNameBytes), "error", boundLog(err.Error(), logSampleBytes))
					ok, d.failed[i] = false, true
				}
				continue
			}
			if err := restoreBackupVia(pin, opDir, c, d, i); err != nil {
				slog.Error("restoring a compose stack file failed", "file", boundLog(c.Rel, logNameBytes), "error", boundLog(err.Error(), logSampleBytes))
				ok, d.failed[i] = false, true
			}
		}
		// What the restore moved aside is compared now, before the temp files
		// and the directories the transaction made are removed: a copy that
		// holds nothing new goes, and one that does stays beside its file.
		if !d.settle(verify) {
			ok = false
		}
		// A displaced copy that is the only copy of a file keeps the operation
		// directory beside it: the backups are the other evidence of the file.
		out.keep = out.keep || d.kept
		for i, c := range j.Changes {
			for _, tmp := range []string{c.Staged, c.Restore} {
				// The restore temp file of a change whose restore failed stays: it
				// says the restored file was never put in place.
				if tmp == "" || (tmp == c.Restore && d.failed[i]) {
					continue
				}
				if err := unlinkPinned(pin, tmp); !gone(err) {
					slog.Error("removing a compose temp file failed", "file", boundLog(tmp, logNameBytes), "error", boundLog(err.Error(), logSampleBytes))
					ok = false
				}
			}
		}
		for i := len(j.Dirs) - 1; i >= 0; i-- {
			// A directory the stack has since filled stays.
			if err := rmdirPinned(pin, j.Dirs[i]); !gone(err) && !errors.Is(err, unix.ENOTEMPTY) && !errors.Is(err, unix.EEXIST) && !errors.Is(err, unix.ENOTDIR) {
				slog.Error("removing a compose stack directory failed", "dir", boundLog(j.Dirs[i], logNameBytes), "error", boundLog(err.Error(), logSampleBytes))
				ok = false
			}
		}
	}
	if !ok {
		return false, undoOutcome{}
	}
	// Leave a stack directory that rollback emptied. Unlinking it by name
	// could remove a different directory installed by another writer.
	if err := syncAffected(j.StacksDir, pin, j, true); err != nil {
		slog.Error("syncing a rolled back compose stack failed", "error", boundLog(err.Error(), logSampleBytes))
		return false, undoOutcome{}
	}
	return true, out
}

// unarmedChanged is for a journal that counts no backups. It lists the files
// whose backup is on disk and whose live file no longer holds what the backup
// holds. arm journals the count before anything in the stack changes, so either
// the count is wrong or someone else changed the file, and the backup may be the
// only copy of the original. pin is the stack directory, nil when there is none,
// and every file is then missing.
func unarmedChanged(pin *os.File, opDir string, j *txnJournal) ([]string, error) {
	var changed []string
	for _, c := range j.Changes {
		if c.Backup == "" {
			continue
		}
		backup, err := os.Lstat(filepath.Join(opDir, c.Backup))
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if pin == nil {
			changed = append(changed, c.Rel)
			continue
		}
		cur, err := inspectPinnedFile(pin, c.Rel, func(size int64) bool { return size == backup.Size() })
		if err != nil {
			return nil, err
		}
		if cur.present && cur.sum != "other" {
			// The hash decides, whatever length the journal recorded.
			sum, err := hashBackup(opDir, c.Backup, nil)
			if err != nil {
				return nil, err
			}
			if sum == cur.sum {
				continue
			}
		}
		changed = append(changed, c.Rel)
	}
	return changed, nil
}

// unarmedUnpinned is unarmedChanged on the stack directory at Own, opened
// without following a link. Nothing is written through it, so which directory it
// is doesn't matter. A directory that is gone, or has a link or a file on its
// path, holds none of the files.
func (cm *ComposeManager) unarmedUnpinned(root *os.Root, opDir string, j *txnJournal) ([]string, error) {
	lost, err := unarmedChanged(nil, opDir, j)
	if err != nil || len(lost) == 0 {
		// No backup to account for, so the stack isn't looked at.
		return nil, err
	}
	pin, sub, err := cm.openPinnedStack(root, j.Own)
	if errors.Is(err, fs.ErrNotExist) || errors.Is(err, unix.ENOTDIR) || errors.Is(err, unix.ELOOP) {
		return lost, nil
	}
	if err != nil {
		return nil, err
	}
	defer func() { _ = pin.Close() }()
	defer func() { _ = sub.Close() }()
	return unarmedChanged(pin, opDir, j)
}

// recoveryPlan is the decision for a whole interrupted transaction. A file is
// compared with what the transaction wrote (the journaled hash) and with what
// it replaced (the backup), and the stack as a whole is decided first:
//
//  1. Any journaled file in neither state (changed, unhashable, over the
//     hashing limit, a replaced file that is gone, a created file holding
//     other content): someone else wrote the stack after the interrupted
//     update. Nothing is restored and the changed files are logged.
//  2. Otherwise, every file at its applied state (a removed file absent, a
//     created or replaced one holding the applied content): the file phase
//     completed, either in the original process or by another writer
//     deploying the same revision. Nothing is restored, the files stay at the
//     new revision, provided the compose input guard accepts the stack. Execute
//     runs the guard after the files are applied, so an applying journal can
//     hold a revision the guard refused; recovery restores that one as rule 3
//     does, and leaves the journal pending when the guard can't decide.
//  3. Otherwise, a mix of original and applied files: a crash between renames.
//     Every file at its applied state is restored, when the journal's own
//     sequence explains the mix. An update applies its changes in journal
//     order, so a crash leaves the applied changes as a prefix of that order.
//     In an applying journal (no restore has ever run) a mix whose applied
//     changes are not a prefix cannot have come from the crash: someone wrote
//     the stack since, and it is treated as rule 1, naming the files that
//     break the order. A change whose applied state is the file's original
//     (same content and mode) says nothing about the order and is skipped.
//
// A journal with no hashes can't be verified, so nothing is touched. A journal
// in the rolling_back state (a rollback or recovery that began restoring) skips
// rule 2 and the prefix check, since a restore that failed on one file and went
// on can leave a hole: it restores every applied file unless rule 1 applies.
type recoveryPlan struct {
	// undo[i] is set for the changes to restore (rule 3).
	undo    []bool
	changed []string
	// forward is set when rule 2 applies. forwardUndo is then what rule 3 would
	// restore, for a recovery that decides against keeping the files.
	forward     bool
	forwardUndo []bool
	// unverified is set for a journal that records no hashes, which restores
	// nothing because it can't be checked.
	unverified bool
	// known are the states each classified file can be in, by its path.
	known map[string]changeStates
}

// fileState is what a file holds: absent, or the hex SHA-256 of its content and
// its permission bits. modeKnown is false for a state whose mode the journal
// doesn't record.
type fileState struct {
	present   bool
	sum       string
	mode      uint32
	modeKnown bool
}

// sameContent reports whether cur, a file as found, has this state's presence
// and content.
func (s fileState) sameContent(cur fileState) bool {
	return s.present == cur.present && s.sum == cur.sum
}

// position is where cur sits in states, a file's original first and then what
// the change wrote, or -1 when it is none of them. Content decides. The
// permission bits only decide between states that have the same content, a
// change that rewrote a file's bytes with other permissions: a live mode equal
// to one state's recorded mode is that state, and one equal to none of them is
// a file someone else changed. A state whose mode the journal doesn't record,
// or a file with no mode, is decided by content alone, and then the latest of
// the states with that content wins. Where only one state has the file's
// content its mode is not looked at: a filesystem that doesn't keep a chmod,
// or a restore that can't reproduce the original's mode, is not a change.
func position(states []fileState, cur fileState) int {
	var same []int
	for k, st := range states {
		if st.sameContent(cur) {
			same = append(same, k)
		}
	}
	switch len(same) {
	case 0:
		return -1
	case 1:
		return same[0]
	}
	if cur.present && cur.modeKnown {
		known := true
		for _, k := range same {
			known = known && states[k].modeKnown
		}
		if known {
			for i := len(same) - 1; i >= 0; i-- {
				if states[same[i]].mode == cur.mode {
					return same[i]
				}
			}
			return -1
		}
	}
	return same[len(same)-1]
}

// planRecovery classifies the first Backed changes, each one file in its
// original state, its applied state or neither. An error means a file couldn't
// be read and the recovery has to be retried.
func planRecovery(pin *os.File, opDir string, j *txnJournal) (recoveryPlan, error) {
	p := recoveryPlan{undo: make([]bool, j.Backed), known: map[string]changeStates{}}
	for _, c := range j.Changes[:j.Backed] {
		if !c.Hashed {
			slog.Warn("compose stack files left as they are: the interrupted update's journal records no hash of what it wrote, so it can't be checked", "stack", boundLog(j.Own, logNameBytes))
			p.unverified = true
			return p, nil
		}
	}
	allApplied := true
	// applied[i] says whether change i is applied, and ordered[i] whether the
	// file's state tells that (it doesn't when the change leaves the file as it
	// was).
	applied := make([]bool, j.Backed)
	ordered := make([]bool, j.Backed)
	for i, c := range j.Changes[:j.Backed] {
		cs, err := buildChangeStates(opDir, j, i)
		if err != nil {
			return p, err
		}
		p.known[c.Rel] = cs
		cur, err := inspectPinnedFile(pin, c.Rel, cs.plausible)
		if err != nil {
			return p, err
		}
		// 0 is the original, 1 applied, and -1 neither.
		pos := position(cs.states, cur)
		if pos < 0 {
			p.changed = append(p.changed, c.Rel)
		} else {
			p.undo[i] = pos > 0
			applied[i] = pos > 0
			ordered[i] = !sameFileState(cs.states[0], cs.states[1])
		}
		if pos != 1 {
			allApplied = false
		}
	}
	// A journal that isn't ordered is v1.10.0's, and is decided as v1.10.0
	// decided it: its rollback went on past a failed restore.
	if len(p.changed) == 0 && !allApplied && j.State != txnRollingBack && j.Ordered {
		p.changed = outOfOrder(j, applied, ordered)
	}
	if len(p.changed) > 0 {
		p.undo = make([]bool, j.Backed)
	} else if allApplied && j.State != txnRollingBack {
		// A rollback in progress means to restore, so only an update that
		// may have completed rolls forward.
		p.forwardUndo = p.undo
		p.undo = make([]bool, j.Backed)
		p.forward = true
	}
	return p, nil
}

// sameFileState reports whether two states of a file can't be told apart: the
// same content, and the same permission bits unless one of them isn't known.
func sameFileState(a, b fileState) bool {
	if !a.sameContent(b) {
		return false
	}
	return !a.present || !a.modeKnown || !b.modeKnown || a.mode == b.mode
}

// outOfOrder lists the files that break the order of an applying journal: those
// of a change that is not applied, though a later change is. A journal's changes
// are applied in order, so the applied ones are a prefix unless the stack was
// written since. Changes that don't show whether they are applied are skipped.
func outOfOrder(j *txnJournal, applied, ordered []bool) []string {
	last := -1
	for i := range j.Backed {
		if ordered[i] && applied[i] {
			last = i
		}
	}
	var files []string
	for i := range last {
		if ordered[i] && !applied[i] {
			files = append(files, j.Changes[i].Rel)
		}
	}
	return files
}

// warnChangedSince logs that a stack was changed since the interrupted update:
// how many files, and a sample of their names, bounded in count and in bytes
// (a journal can list thousands of paths, each up to a path's length) and with
// control characters stripped, since the names come from the stack.
func warnChangedSince(own string, files []string) {
	sample := make([]string, 0, logSampleNames)
	for _, f := range files[:min(len(files), logSampleNames)] {
		sample = append(sample, boundLog(f, logNameBytes))
	}
	slog.Warn("compose stack changed after an interrupted update, nothing restored",
		"stack", boundLog(own, logNameBytes), "changed", len(files), "files", boundLog(strings.Join(sample, ", "), logSampleBytes))
}

// boundLog makes a value from disk fit a log field: control characters are
// dropped, and what is longer than limit bytes is cut on a character boundary
// with "..." in place of the rest, so the result is at most limit bytes.
func boundLog(value string, limit int) string {
	value = applog.StripControl(value)
	if len(value) <= limit {
		return value
	}
	cut := limit - len("...")
	for cut > 0 && !utf8.RuneStart(value[cut]) {
		cut--
	}
	return value[:cut] + "..."
}

// classifyOpenError says what a failed open of a journaled stack file means. A
// file that isn't there is absent. A link where a file or directory should be,
// a file where a directory should be, a directory, FIFO, socket or device are
// positively something nobody journaled, and read as the content "other"; a
// socket arrives as errNotRegular, once openPinnedFile has confirmed it.
// Anything else (EIO, ENOMEM, EACCES, descriptor limits, a failed stat, an
// ENXIO nothing confirmed) says nothing about what the file holds, so it is an
// error and the recovery is retried: guessing "other" would authorize giving up
// the journal.
func classifyOpenError(err error) (sum string, present bool, _ error) {
	switch {
	case errors.Is(err, errUnconfirmed):
		return "", false, err
	case errors.Is(err, unix.ENOENT):
		return "", false, nil
	case errors.Is(err, unix.ELOOP), errors.Is(err, unix.ENOTDIR), errors.Is(err, unix.EISDIR), errors.Is(err, errNotRegular):
		return "other", true, nil
	}
	return "", false, err
}

// txnHashRead wraps the reader a stack file is hashed through, a variable so
// tests can count what recovery reads.
var txnHashRead = func(f *os.File) io.Reader { return f }

// hashPinnedFile returns the hex SHA-256 of rel below the pinned directory.
// present is false for a file that isn't there. Anything that is positively not
// the transaction's regular file (a link, a directory, a special file, more than
// a backup can hold) reads as content nobody journaled, never as an error; a
// failure that doesn't say what is there (see classifyOpenError) is one.
func hashPinnedFile(pin *os.File, rel string) (sum string, present bool, err error) {
	cur, err := inspectPinnedFile(pin, rel, nil)
	return cur.sum, cur.present, err
}

// inspectPinnedFile is hashPinnedFile that also returns the file's permission
// bits, and reads the file only when plausible says its length could be one of
// the states the journal knows. A file of any other length is "other" without
// being read, so a large file someone else wrote costs a stat, not a hash. A
// nil plausible hashes every file.
func inspectPinnedFile(pin *os.File, rel string, plausible func(size int64) bool) (fileState, error) {
	cur, _, err := inspectPinnedFileID(pin, rel, plausible)
	return cur, err
}

// inspectPinnedFileID is inspectPinnedFile that also returns the identity of
// the file it read, from its descriptor, so a caller that goes on to remove it
// can check the name still refers to the same inode (unlinkInspected). The
// identity is only set when a file was opened.
func inspectPinnedFileID(pin *os.File, rel string, plausible func(size int64) bool) (fileState, fileID, error) {
	other := fileState{present: true, sum: "other"}
	f, err := txnOpenPinned(pin, rel)
	if err != nil {
		sum, present, err := classifyOpenError(err)
		return fileState{present: present, sum: sum}, fileID{}, err
	}
	defer func() { _ = f.Close() }()
	info, err := txnFstat(f)
	if err != nil {
		return fileState{}, fileID{}, err
	}
	id, err := fileIDOfFd(int(f.Fd())) // #nosec G115 -- a descriptor fits an int.
	if err != nil {
		return fileState{}, fileID{}, err
	}
	if size := info.Size(); size > txnMaxBackupFile || (plausible != nil && !plausible(size)) {
		return other, id, nil
	}
	h := sha256.New()
	n, err := copyToHash(h, io.LimitReader(txnHashRead(f), txnMaxBackupFile+1))
	if err != nil {
		return fileState{}, fileID{}, err
	}
	if n > txnMaxBackupFile {
		return other, id, nil
	}
	return fileState{present: true, sum: hex.EncodeToString(h.Sum(nil)), mode: uint32(info.Mode().Perm()), modeKnown: true}, id, nil
}

// hashBufs holds the copy buffers of the recovery hashes. A hash has no
// ReadFrom, so io.Copy would allocate a 32 KiB buffer for every file hashed,
// which was most of what a recovery scan allocated.
var hashBufs = sync.Pool{New: func() any { b := make([]byte, 32<<10); return &b }}

// copyToHash is io.Copy into a hash with a pooled buffer.
func copyToHash(h hash.Hash, r io.Reader) (int64, error) {
	buf := hashBufs.Get().(*[]byte)
	defer hashBufs.Put(buf)
	return io.CopyBuffer(h, r, *buf)
}

// checkBackupSize refuses a backup whose length is not the one the journal
// recorded when it was made: a truncated or extended copy is not the file it
// stands for. size is nil for a journal that didn't record one.
func checkBackupSize(f *os.File, name string, size *int64) error {
	if size == nil {
		return nil
	}
	info, err := f.Stat()
	if err != nil {
		return err
	}
	if info.Size() != *size {
		return fmt.Errorf("the backup %s is %d bytes, the journal recorded %d", name, info.Size(), *size)
	}
	return nil
}

// hashBackup returns the hex SHA-256 of a backup in the operation directory,
// after checking its length against size.
func hashBackup(opDir, name string, size *int64) (string, error) {
	f, err := os.Open(filepath.Join(opDir, name)) // #nosec G304 -- a backup the journal names, checked to be a plain name.
	if err != nil {
		return "", err
	}
	defer func() { _ = f.Close() }()
	if err := checkBackupSize(f, name, size); err != nil {
		return "", err
	}
	info, err := f.Stat()
	if err != nil {
		return "", err
	}
	h := sha256.New()
	n, err := copyToHash(h, io.LimitReader(f, txnMaxBackupFile+1))
	if err != nil {
		return "", err
	}
	// A hash of fewer bytes than the file has is of some other file.
	if n != info.Size() {
		return "", fmt.Errorf("the backup %s was read as %d bytes, it is %d", name, n, info.Size())
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// restoreBackup puts a saved file back over its path in one rename, through a
// restore temp file the journal names. Both names are reached through parents
// opened below the pinned directory without following a link, and a parent
// that no longer exists is made again. The copy is streamed, the file keeps its
// owner and mode, and it is synced before the rename.
func restoreBackup(pin *os.File, opDir string, c stackChange) error {
	return restoreBackupVia(pin, opDir, c, nil, 0)
}

// restoreBackupVia is restoreBackup for change i of a journal. With a displacer
// the entry the file is restored over is moved aside and settled afterwards,
// and without one it is replaced by the rename.
func restoreBackupVia(pin *os.File, opDir string, c stackChange, d *displacer, i int) error {
	src, err := os.Open(filepath.Join(opDir, c.Backup)) // #nosec G304 -- a backup the journal names, checked to be a plain name.
	if err != nil {
		return err
	}
	defer func() { _ = src.Close() }()
	if err := checkBackupSize(src, c.Backup, c.BackupSize); err != nil {
		return err
	}
	rdir, err := walkDir(pin, filepath.Dir(c.Restore), true)
	if err != nil {
		return err
	}
	defer rdir.close()
	tdir, err := walkDir(pin, filepath.Dir(c.Rel), true)
	if err != nil {
		return err
	}
	defer tdir.close()
	rname := filepath.Base(c.Restore)
	// The name is the journal's own. A leftover from an earlier attempt goes.
	if err := unix.Unlinkat(rdir.fd, rname, 0); err != nil && !errors.Is(err, unix.ENOENT) {
		return err
	}
	fd, err := unix.Openat(rdir.fd, rname, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0o600)
	if err != nil {
		return err
	}
	f := os.NewFile(uintptr(fd), filepath.Join(pin.Name(), c.Restore)) // #nosec G115 -- a descriptor is not negative here.
	fail := func(err error) error {
		_ = f.Close()
		_ = unix.Unlinkat(rdir.fd, rname, 0)
		return err
	}
	// Ownership first: changing it clears set-id bits the mode may then set.
	// Not being allowed to (EPERM, an agent that isn't root) is the one case
	// that keeps going, with the agent's ownership. Anything else would commit
	// a restore that leaves the file unusable to its workload, so it fails and
	// the backup stays.
	if c.HasOwner {
		if err := txnChown(f, int(c.UID), int(c.GID)); err != nil {
			if !errors.Is(err, syscall.EPERM) {
				return fail(fmt.Errorf("restoring the owner of %q: %w", c.Rel, err))
			}
			slog.Warn("restoring a compose stack file's owner is not permitted, keeping the agent's", "file", boundLog(c.Rel, logNameBytes), "error", boundLog(err.Error(), logSampleBytes))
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
	if c.BackupSize != nil && n != *c.BackupSize {
		return fail(fmt.Errorf("the backup of %q changed while it was being restored: %d bytes, the journal recorded %d", c.Rel, n, *c.BackupSize))
	}
	if err := txnFsync(f); err != nil {
		return fail(err)
	}
	if err := f.Close(); err != nil {
		_ = unix.Unlinkat(rdir.fd, rname, 0)
		return err
	}
	if d != nil {
		if err := d.place(rdir, rname, tdir, filepath.Dir(c.Rel), filepath.Base(c.Rel), i); err != nil {
			if !errors.Is(err, errDisplacedStranded) {
				_ = unix.Unlinkat(rdir.fd, rname, 0)
			}
			return err
		}
		return nil
	}
	if err := unix.Renameat(rdir.fd, rname, tdir.fd, filepath.Base(c.Rel)); err != nil {
		_ = unix.Unlinkat(rdir.fd, rname, 0)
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

// ProbeTxnDir checks, without taking a lock or leaving an operation directory
// behind, that an existing state directory can hold a durable compose-txn
// directory and that an operation directory can be made in it. The compose-txn
// directory itself stays.
func ProbeTxnDir(stateDir string) error {
	base := filepath.Join(stateDir, composeTxnDirName)
	if err := os.Mkdir(base, 0o700); err != nil && !errors.Is(err, fs.ErrExist) {
		return err
	}
	if err := syncDirPath(filepath.Dir(base)); err != nil {
		return err
	}
	if err := syncDirPath(base); err != nil {
		return err
	}
	probe, err := os.MkdirTemp(base, "tmp-probe-")
	if err != nil {
		return err
	}
	return os.Remove(probe)
}

// TxnStateDir picks the state directory a ComposeManager journals under (see
// WithTxnDir). A directory the operator set (STATE_DIR or KEY_ROTATION_DIR) is
// used as is, so an update is refused when it can't hold the journal, which is
// the recovery they asked for. The default is probed once without creating
// the state directory itself. When it can't hold the journal, it logs one
// warning and returns "", which keeps the backups in a temporary directory so
// Compose updates still work.
func TxnStateDir(stateDir string, explicit bool) string {
	if stateDir == "" || explicit {
		return stateDir
	}
	if err := ProbeTxnDir(stateDir); err != nil {
		slog.Warn("the state directory is not writable, so Compose updates keep their backups in a temporary directory and an interrupted update can't be recovered after a restart; mount a writable volume at /data/credentials or set STATE_DIR",
			"state_dir", stateDir, "error", err)
		return ""
	}
	return stateDir
}

// markTxnPending records that the transaction in opDir, for the stack at own,
// could not be finished, so the stacks it overlaps take no operation until it
// has been (see lockStackAdmitted).
func (cm *ComposeManager) markTxnPending(own, opDir string) {
	cm.txnMu.Lock()
	defer cm.txnMu.Unlock()
	if cm.txnPending == nil {
		cm.txnPending = map[string]string{}
	}
	cm.txnPending[opDir] = own
	delete(cm.txnUnknown, opDir)
}

// markTxnUnknown records that the transaction in opDir could not be read, so
// which stack it belongs to is not known. Until it can be, no stack takes an
// operation that might overlap it, which is all of them.
func (cm *ComposeManager) markTxnUnknown(opDir string) {
	cm.txnMu.Lock()
	defer cm.txnMu.Unlock()
	if cm.txnUnknown == nil {
		cm.txnUnknown = map[string]bool{}
	}
	cm.txnUnknown[opDir] = true
}

// clearTxn forgets opDir: it is gone, or is not ours to finish.
func (cm *ComposeManager) clearTxn(opDir string) {
	cm.txnMu.Lock()
	defer cm.txnMu.Unlock()
	delete(cm.txnPending, opDir)
	delete(cm.txnUnknown, opDir)
}

var errTxnScanIncomplete = errors.New("the compose transaction directory could not be scanned for interrupted updates yet, so which stacks they hold is not known; the stack takes no operation until it has been")

var errTxnUnresolved = errors.New("an earlier update was interrupted and its previous files could not be restored yet; the stack takes no operation until they are. If its journal under STATE_DIR/compose-txn can't be finished, remove that operation directory to give up its backups")

// unresolvedFor lists the unresolved transactions an operation on the stack at
// own can't go ahead beside: those for the same stack, for a stack above it,
// which can cover the files of this one, and for a stack below it, whose files
// this one can replace. unknown is the ones whose stack is not known.
func (cm *ComposeManager) unresolvedFor(own string) (overlapping map[string]string, unknown []string) {
	cm.txnMu.Lock()
	defer cm.txnMu.Unlock()
	// Owners compare folded (foldStackKey), so a journal written for "APP" holds
	// "app" back, and one written by an earlier build with its spelling stored
	// as-is still matches.
	var foldedOwn string
	if len(cm.txnPending) > 0 {
		foldedOwn = foldStackKey(own)
	}
	for opDir, o := range cm.txnPending {
		foldedO := foldStackKey(o)
		if foldedO == foldedOwn || pathWithin(foldedO, foldedOwn) || pathWithin(foldedOwn, foldedO) {
			if overlapping == nil {
				overlapping = map[string]string{}
			}
			overlapping[opDir] = o
		}
	}
	for opDir := range cm.txnUnknown {
		unknown = append(unknown, opDir)
	}
	slices.Sort(unknown)
	return overlapping, unknown
}

// ownOf is the stack directory of key below the stacks directory.
func (cm *ComposeManager) ownOf(stackDirKey string) (string, bool) {
	base, err := canonicalStackLockPath(cm.stacksDir)
	if err != nil {
		return "", false
	}
	own, err := filepath.Rel(base, stackDirKey)
	if err != nil || !validRel(own) {
		return "", false
	}
	return own, true
}

// checkTxnPending refuses an operation on a stack that overlaps one whose last
// transaction is unresolved, or while any transaction's stack is not known.
// Left alone, a later update's commit would be followed by a restart replaying
// the old journal over it.
func (cm *ComposeManager) checkTxnPending(stackDirKey string) error {
	if cm.scanIncomplete() {
		return errTxnScanIncomplete
	}
	own, ok := cm.ownOf(stackDirKey)
	if !ok {
		return nil
	}
	overlapping, unknown := cm.unresolvedFor(own)
	if len(overlapping) == 0 && len(unknown) == 0 {
		return nil
	}
	return errTxnUnresolved
}

// lockStackAdmitted locks the stack's directory chain for an operation, once
// no unresolved transaction overlaps the stack. It retries the unresolved ones
// first, each holding the lock chain of its own stack, so a retry never runs
// beside an operation on the stack it restores. A transaction left unresolved
// by an operation that finished meanwhile sends it round again.
func (cm *ComposeManager) lockStackAdmitted(ctx context.Context, stackDirKey string) (func(), error) {
	var last error
	for range 2 {
		if err := cm.retryTxns(ctx, stackDirKey); err != nil {
			return nil, err
		}
		unlock, err := cm.lockStackChain(ctx, stackDirKey)
		if err != nil {
			return nil, err
		}
		if last = cm.checkTxnPending(stackDirKey); last == nil {
			return unlock, nil
		}
		unlock()
	}
	return nil, last
}

// retryTxns tries to finish the unresolved transactions that overlap the
// stack, and the ones whose stack is not known yet.
func (cm *ComposeManager) retryTxns(ctx context.Context, stackDirKey string) error {
	if err := cm.finishScan(); err != nil {
		return err
	}
	own, ok := cm.ownOf(stackDirKey)
	if !ok {
		return nil
	}
	overlapping, unknown := cm.unresolvedFor(own)
	if len(overlapping) == 0 && len(unknown) == 0 {
		return nil
	}
	for _, opDir := range unknown {
		if err := cm.recoverOwned(ctx, opDir, ""); err != nil {
			return err
		}
	}
	overlapping, _ = cm.unresolvedFor(own)
	for opDir, o := range overlapping {
		if err := cm.recoverOwned(ctx, opDir, o); err != nil {
			return err
		}
	}
	return nil
}

// recoverOwned retries one unresolved transaction while holding the lock chain
// of the stack it belongs to: exclusive on the stack and shared on the
// directories above it, as an operation on it would. own is "" when it isn't
// known, and is then read from the journal. A cancelled wait for the lock is
// the only error: an unfinished transaction stays recorded and is refused by
// checkTxnPending.
func (cm *ComposeManager) recoverOwned(ctx context.Context, opDir, own string) error {
	if own == "" {
		j, err := cm.readOwnedJournal(opDir)
		if errors.Is(err, fs.ErrNotExist) {
			// No journal to read yet: a live holder that hasn't written its first
			// one, or an abandoned directory that never did. The flock tells
			// which, and with no journal there's nothing to restore.
			if cm.settleJournalless(opDir) {
				return nil
			}
			j, err = cm.readOwnedJournal(opDir)
		}
		if err != nil {
			return nil
		}
		if j == nil {
			cm.clearTxn(opDir)
			return nil
		}
		own = j.Own
		cm.markTxnPending(own, opDir)
	}
	base, err := canonicalStackLockPath(cm.stacksDir)
	if err != nil {
		return nil
	}
	unlock, err := cm.lockStackChain(ctx, filepath.Join(base, own))
	if err != nil {
		return err
	}
	defer unlock()
	cm.recoverTxn(opDir)
	return nil
}

// readOwnedJournal reads the journal of opDir without its lock and returns it
// when it is one of this stacks directory's. nil with no error is a journal
// that can never be this agent's to finish: one that fails its checksum, one it
// can't parse, or another stacks directory's. A read error is returned, and the
// transaction stays unknown; fs.ErrNotExist among them, since a directory that
// has no journal yet may be a live holder's that is about to write one.
func (cm *ComposeManager) readOwnedJournal(opDir string) (*txnJournal, error) {
	file, err := txnReadJournal(opDir)
	if err != nil {
		return nil, err
	}
	// The caller lets go of the stack for one of these and never gets to
	// recoverTxn, so the refusal is logged here.
	op := applog.Sanitize(filepath.Base(opDir))
	data, err := openJournal(file)
	if err != nil {
		slog.Error("compose transaction journal is not one this version can read, left alone", "op", op, "error", err.Error())
		return nil, nil
	}
	var j txnJournal
	if json.Unmarshal(data, &j) != nil {
		slog.Error("compose transaction journal is not one this version can read, left alone", "op", op)
		return nil, nil
	}
	if err := j.validate(); err != nil {
		slog.Error("compose transaction journal is not one this version can use, left alone", "op", op, "stack", boundLog(j.Own, logNameBytes), "error", boundLog(err.Error(), logSampleBytes))
		return nil, nil
	}
	if current, err := filepath.Abs(cm.stacksDir); err != nil || filepath.Clean(j.StacksDir) != current {
		return nil, nil
	}
	return &j, nil
}

// RecoverComposeTxns finishes the transactions an earlier run left in the
// transaction directory: one still applying is rolled back to the previous
// stack revision, one already committed is removed. A transaction for another
// stacks directory is left alone. One a running agent holds, or that can't be
// read, is kept as unresolved and retried before an operation on a stack it can
// overlap. It logs one line per transaction. A scan that could not list the
// directory is not complete: until one is, which is retried before each
// operation, no stack takes an operation, since an interrupted update nobody
// has seen yet could belong to any of them.
func (cm *ComposeManager) RecoverComposeTxns() {
	if cm.txnDir == "" {
		return
	}
	cm.scanMu.Lock()
	defer cm.scanMu.Unlock()
	cm.setScanIncomplete(!cm.scanTxns())
}

// finishScan runs the scan again while the last one was incomplete, and
// refuses with errTxnScanIncomplete while it still is.
func (cm *ComposeManager) finishScan() error {
	if !cm.scanIncomplete() {
		return nil
	}
	cm.scanMu.Lock()
	defer cm.scanMu.Unlock()
	if cm.scanIncomplete() {
		cm.setScanIncomplete(!cm.scanTxns())
	}
	if cm.scanIncomplete() {
		return errTxnScanIncomplete
	}
	return nil
}

func (cm *ComposeManager) scanIncomplete() bool {
	cm.txnMu.Lock()
	defer cm.txnMu.Unlock()
	return cm.txnScanIncomplete
}

func (cm *ComposeManager) setScanIncomplete(v bool) {
	cm.txnMu.Lock()
	defer cm.txnMu.Unlock()
	cm.txnScanIncomplete = v
}

// txnReadDirBatch lists up to n entries of the transaction directory or of an
// operation directory, a variable so tests can fail a listing.
var txnReadDirBatch = func(d *os.File, n int) ([]os.DirEntry, error) { return d.ReadDir(n) }

// scanTxns recovers every operation directory in the transaction directory and
// reports whether it listed all of them. A directory that is not scanned
// because it overlaps the stacks directory counts as complete: nothing is ever
// journaled there (see makeOpDir), so there is nothing to find.
func (cm *ComposeManager) scanTxns() bool {
	budget := &retainBudget{}
	cm.txnMu.Lock()
	cm.retainScan = budget
	cm.txnMu.Unlock()
	defer func() {
		cm.txnMu.Lock()
		cm.retainScan = nil
		cm.txnMu.Unlock()
	}()
	if err := checkTxnOverlap(cm.txnDir, cm.stacksDir); err != nil {
		slog.Error("compose transaction directory is not scanned", "dir", applog.Sanitize(cm.txnDir), "error", boundLog(err.Error(), logSampleBytes))
		return errors.Is(err, errTxnDirOverlap)
	}
	retained, err := cm.retainedDir()
	if err == nil {
		err = checkRetainedOverlap(retained, cm.stacksDir)
	}
	if err != nil {
		slog.Error("retained compose transactions are not reconciled", "dir", applog.Sanitize(retained), "error", boundLog(err.Error(), logSampleBytes))
	} else {
		cm.reconcileRetained(retained)
	}
	d, err := os.Open(cm.txnDir) // #nosec G304 -- the configured transaction directory.
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return true
		}
		slog.Error("reading the compose transaction directory", "dir", applog.Sanitize(cm.txnDir), "error", boundLog(err.Error(), logSampleBytes))
		return false
	}
	defer func() { _ = d.Close() }()
	for {
		entries, err := txnReadDirBatch(d, txnReadBatch)
		for _, e := range entries {
			name := e.Name()
			if e.IsDir() && (txnOpNameRe.MatchString(name) || txnTmpNameRe.MatchString(name)) {
				cm.recoverTxn(filepath.Join(cm.txnDir, name))
			}
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				return true
			}
			slog.Error("reading the compose transaction directory", "dir", applog.Sanitize(cm.txnDir), "error", boundLog(err.Error(), logSampleBytes))
			return false
		}
	}
}

// txnReadJournal is readJournal, a variable so tests can fail a read.
var txnReadJournal = readJournal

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
// reports whether the directory is gone. What it can't finish it records, by
// stack when the journal says which, and as unknown when it couldn't read that.
func (cm *ComposeManager) recoverTxn(opDir string) bool {
	op := applog.Sanitize(filepath.Base(opDir))
	lock, err := lockOpDir(opDir)
	if errors.Is(err, fs.ErrNotExist) {
		cm.clearTxn(opDir)
		// A temporary name that is gone may have been published under its
		// final one, by a holder that is still using it.
		if published, ok := publishedOpDir(opDir); ok {
			return cm.recoverTxn(published)
		}
		return true
	}
	if errors.Is(err, errTxnBusy) {
		slog.Info("compose transaction belongs to a running update, left alone", "op", op)
		// Its journal can be read without the lock, which tells which stack it
		// holds, so an update of an overlapping stack waits for it if the
		// holder is gone by then.
		cm.noteUnlocked(opDir)
		return false
	}
	if err != nil {
		slog.Error("compose transaction can't be locked, left alone", "op", op, "error", boundLog(err.Error(), logSampleBytes))
		cm.markTxnUnknown(opDir)
		return false
	}
	defer func() { _ = lock.Close() }()

	file, err := txnReadJournal(opDir)
	if errors.Is(err, fs.ErrNotExist) {
		// The journal is written before the first change, so nothing was
		// applied.
		retained, err := cm.retireOp(opDir)
		if err != nil {
			slog.Error("compose transaction had no journal and could not be discarded", "op", op, "error", boundLog(err.Error(), logSampleBytes))
			cm.markTxnUnknown(opDir)
			return false
		}
		if !retained {
			slog.Info("compose transaction had no journal, discarded", "op", op)
		}
		cm.clearTxn(opDir)
		return true
	}
	if err != nil {
		slog.Error("compose transaction journal is unreadable, left alone", "op", op, "error", boundLog(err.Error(), logSampleBytes))
		cm.markTxnUnknown(opDir)
		return false
	}
	data, err := openJournal(file)
	if err != nil {
		slog.Error("compose transaction journal is not one this version can read, left alone", "op", op, "error", err.Error())
		cm.clearTxn(opDir)
		return false
	}
	var j txnJournal
	if err := json.Unmarshal(data, &j); err != nil {
		slog.Error("compose transaction journal is not one this version can read, left alone", "op", op)
		cm.clearTxn(opDir)
		return false
	}
	// What a refusal names, from a journal that hasn't been checked.
	refused := []any{"op", op, "stack", boundLog(j.Own, logNameBytes), "files", min(len(j.Changes), txnMaxChanges)}
	if err := j.validate(); err != nil {
		slog.Error("compose transaction journal is not one this version can use, left alone", append(refused, "error", boundLog(err.Error(), logSampleBytes))...)
		cm.clearTxn(opDir)
		return false
	}
	current, err := filepath.Abs(cm.stacksDir)
	if err != nil || filepath.Clean(j.StacksDir) != current {
		slog.Warn("compose transaction belongs to another stacks directory, left alone", "op", op, "stacksDir", boundLog(j.StacksDir, logSampleBytes))
		cm.clearTxn(opDir)
		return false
	}
	if err := j.checkBackups(lock); errors.Is(err, errUnnamedBackup) {
		slog.Error("compose transaction journal is not one this version can use, left alone", append(refused, "error", boundLog(err.Error(), logSampleBytes))...)
		cm.clearTxn(opDir)
		return false
	} else if err != nil {
		slog.Error("compose transaction directory can't be listed, left alone", append(refused, "error", boundLog(err.Error(), logSampleBytes))...)
		// Only an update still to be undone holds its stack.
		if j.State == txnApplying || j.State == txnRollingBack {
			cm.markTxnPending(j.Own, opDir)
		} else {
			cm.clearTxn(opDir)
		}
		return false
	}
	switch j.State {
	case txnCommitted:
		retained, err := cm.retireOp(opDir)
		if err != nil {
			slog.Error("compose transaction was committed but its backups could not be removed", "op", op, "error", boundLog(err.Error(), logSampleBytes))
			return false
		}
		if !retained {
			slog.Info("compose transaction was committed, backups removed", "op", op)
		}
		cm.clearTxn(opDir)
		return true
	case txnApplying, txnRollingBack:
		if cm.rollbackInterrupted(opDir, op, &j) {
			cm.clearTxn(opDir)
			return true
		}
		cm.markTxnPending(j.Own, opDir)
		return false
	default:
		slog.Error("compose transaction has an unknown state, left alone", append(refused, "state", boundLog(j.State, logNameBytes))...)
		cm.clearTxn(opDir)
		return false
	}
}

// noteUnlocked records a transaction whose lock another holder has, from its
// journal read without the lock.
func (cm *ComposeManager) noteUnlocked(opDir string) {
	j, err := cm.readOwnedJournal(opDir)
	if err != nil {
		cm.markTxnUnknown(opDir)
	} else if j == nil {
		cm.clearTxn(opDir)
	} else {
		cm.markTxnPending(j.Own, opDir)
	}
}

// publishedOpDir is the name a temporary operation directory is published
// under (see makeOpDir).
func publishedOpDir(opDir string) (string, bool) {
	name, ok := strings.CutPrefix(filepath.Base(opDir), "tmp-")
	if !ok || !txnTmpNameRe.MatchString(filepath.Base(opDir)) {
		return "", false
	}
	return filepath.Join(filepath.Dir(opDir), name), true
}

// settleJournalless deals with an unknown operation directory whose journal
// could not be read because there is none, and reports whether it is dealt
// with. It decides under the directory's lock: one a live holder has stays
// unknown, since the journal it is about to write names a stack; one nobody
// holds has nothing to restore and is removed; and a temporary name that has
// been published is followed to the name it has now. false means a journal
// turned up, and the caller reads it.
func (cm *ComposeManager) settleJournalless(opDir string) bool {
	lock, err := lockOpDir(opDir)
	if errors.Is(err, fs.ErrNotExist) {
		cm.clearTxn(opDir)
		if published, ok := publishedOpDir(opDir); ok {
			cm.markTxnUnknown(published)
			return cm.settleJournalless(published)
		}
		return true
	}
	if err != nil {
		return true
	}
	defer func() { _ = lock.Close() }()
	if _, err := txnReadJournal(opDir); err == nil {
		return false
	} else if !errors.Is(err, fs.ErrNotExist) {
		return true
	}
	op := applog.Sanitize(filepath.Base(opDir))
	retained, err := cm.retireOp(opDir)
	if err != nil {
		slog.Error("compose transaction had no journal and could not be discarded", "op", op, "error", boundLog(err.Error(), logSampleBytes))
		return true
	}
	if !retained {
		slog.Info("compose transaction had no journal, discarded", "op", op)
	}
	cm.clearTxn(opDir)
	return true
}

// persistApplying writes the journal as applying again (a rolling_back one
// stays rolling_back, it is already the decision to restore), durably: a temp file,
// fsync, rename and the directory's sync, under the operation directory's lock.
// A journal that reads applying may be the visible half of a decision that
// isn't durable yet, a commit marker that was taken back whose demotion hasn't
// reached the disk, and a power loss part-way through a recovery would then
// bring the committed marker back over a half-restored stack.
func persistApplying(opDir string, j *txnJournal) error {
	applying := *j
	if applying.State != txnRollingBack {
		applying.State = txnApplying
	}
	data, err := json.Marshal(&applying)
	if err != nil {
		return err
	}
	if _, err := writeFileDurably(filepath.Join(opDir, txnJournalName), sealJournal(data), 0o600); err != nil {
		return fmt.Errorf("making the applying journal durable: %w", err)
	}
	return nil
}

// persistRollingBack writes the journal as rolling_back, durably (see
// persistApplying).
func persistRollingBack(opDir string, j *txnJournal) error {
	rolling := *j
	rolling.State = txnRollingBack
	data, err := json.Marshal(&rolling)
	if err != nil {
		return err
	}
	if _, err := writeFileDurably(filepath.Join(opDir, txnJournalName), sealJournal(data), 0o600); err != nil {
		return fmt.Errorf("making the rolling_back journal durable: %w", err)
	}
	return nil
}

// rollbackInterrupted undoes an applying journal and removes its directory. It
// works through the stack directory the journal recorded, found without
// following a link and checked against the recorded device and inode; one that
// has been replaced is not touched. A stack directory that is gone is only a
// reason to drop the journal when the journal shows the transaction created
// it: otherwise the backups are the only copy of files it replaced, and they
// stay. A journal that counts no backups has nothing to undo: its directory is
// retired, or retained when the backups beside it don't match their files (see
// unarmedChanged) or can't be checked.
func (cm *ComposeManager) rollbackInterrupted(opDir, op string, j *txnJournal) bool {
	root, err := os.OpenRoot(cm.stacksDir)
	if err != nil {
		slog.Error("compose transaction can't be rolled back, left alone", "op", op, "error", boundLog(err.Error(), logSampleBytes))
		return false
	}
	defer func() { _ = root.Close() }()
	var pin *os.File
	// lost and unread are what stops a journal that counts no backups from
	// being retired.
	var lost []string
	var unread error
	if j.Backed > 0 {
		p, sub, err := cm.openPinnedStack(root, j.Own)
		if errors.Is(err, fs.ErrNotExist) {
			if j.OwnCreated && !hasArmedBackup(j) {
				// The transaction made this directory and it has been removed
				// since: nothing it replaced was ever in it.
				return cm.retire(opDir, op, "compose transaction's stack directory no longer exists, discarding it")
			}
			slog.Error("compose transaction's stack directory no longer exists, its backups are kept", "op", op)
			return false
		}
		if err != nil {
			slog.Error("compose transaction's stack directory can't be opened, left alone", "op", op, "error", boundLog(err.Error(), logSampleBytes))
			return false
		}
		defer func() { _ = p.Close() }()
		defer func() { _ = sub.Close() }()
		info, err := sub.Stat(".")
		if err != nil {
			slog.Error("compose transaction's stack directory can't be read, left alone", "op", op, "error", boundLog(err.Error(), logSampleBytes))
			return false
		}
		if id, ok := dirIDOf(info); !ok || id != *j.OwnID {
			slog.Error("compose transaction's stack directory is not the one it started in, left alone", "op", op)
			return false
		}
		pin = p
	} else {
		// pin stays nil: with nothing armed the undo leaves the stack alone.
		lost, unread = cm.unarmedUnpinned(root, opDir, j)
		if unread != nil {
			// Once more before giving up: retaining can push out an older
			// retained directory, and a read error may not repeat.
			lost, unread = cm.unarmedUnpinned(root, opDir, j)
		}
	}
	// The first two cases leave the stack as it is without being able to check
	// it.
	undone, out := true, undoOutcome{keep: true, unchecked: true}
	switch {
	case unread != nil:
		// There is nothing to undo, so a read that fails every time must not
		// hold the stack.
		slog.Warn("compose stack files can't be checked against an interrupted update's backups, nothing restored", "stack", boundLog(j.Own, logNameBytes), "error", boundLog(unread.Error(), logSampleBytes))
	case len(lost) > 0:
		warnChangedSince(j.Own, lost)
	default:
		// The first write of the recovery is about to happen: the decision to
		// undo is made durable first, and the transaction stays unresolved if it
		// can't be.
		if err := persistApplying(opDir, j); err != nil {
			slog.Error("compose transaction can't be rolled back yet, left for the next attempt", "op", op, "error", boundLog(err.Error(), logSampleBytes))
			return false
		}
		var gate func() error
		if j.State == txnApplying && pin != nil {
			gate = func() error { return recoveryGuard(cm, j.Own, pin) }
		}
		undone, out = undoTxnKeep(pin, opDir, j, true, gate, cm.txnDir != "", false)
	}
	if !undone {
		if out.blocked {
			return false
		}
		slog.Error("compose transaction was only partly rolled back, left for the next attempt", "op", op)
		return false
	}
	if out.keep {
		outcome := "restored nothing, its journal and backups are kept"
		switch {
		case out.unchecked:
		case out.restored:
			outcome = "rolled back, a displaced file was kept and so are its journal and backups"
		default:
			outcome = "needed no file restored, a displaced file was kept and so are its journal and backups"
		}
		retained, err := cm.retainKept(opDir)
		if err != nil {
			slog.Error("compose transaction was recovered but its directory could not be moved aside, the journal stays pending", "op", op, "restored", out.restored, "error", boundLog(err.Error(), logSampleBytes))
			return false
		}
		slog.Warn("compose transaction was interrupted and "+outcome, "op", op, "retained", applog.Sanitize(retained), "changes", len(j.Changes))
		return true
	}
	retained, err := cm.retireOp(opDir)
	if err != nil {
		if _, statErr := os.Lstat(filepath.Join(opDir, txnJournalName)); errors.Is(statErr, fs.ErrNotExist) {
			// The journal is gone, so what is left is a directory with no journal,
			// which the next attempt only deletes.
			slog.Error("compose transaction was rolled back but removing its directory is incomplete, what is left is discarded on the next attempt", "op", op, "error", boundLog(err.Error(), logSampleBytes))
		} else {
			slog.Error("compose transaction was rolled back but its journal could not be removed, the journal stays pending", "op", op, "error", boundLog(err.Error(), logSampleBytes))
		}
		return false
	}
	if !retained {
		slog.Warn("compose transaction was interrupted and its journal retired", "op", op, "changes", len(j.Changes))
	}
	return true
}

// retainBudget is what one recovery scan may spend waiting for the retained
// directory's lock: one wait. After the lock has timed out once, every other
// operation that needs it in the same scan stays pending at once. Guarded by
// the manager's txnMu.
type retainBudget struct{ spent bool }

// retainKept moves an operation directory whose journal and backups must stay
// into the retained directory, after checking it can't overlap the stacks, and
// returns where it is. With no state directory it stays where it is.
func (cm *ComposeManager) retainKept(opDir string) (string, error) {
	retained, err := cm.retainedDir()
	if errors.Is(err, errNoStateDir) {
		leftInPlace(opDir)
		return opDir, nil
	}
	if err == nil {
		err = checkRetainedOverlap(retained, cm.stacksDir)
	}
	if err != nil {
		return "", err
	}
	return cm.retainOpTo(opDir, retained)
}

// leftInPlace says where the journal and backups are when there is no state
// directory to retain them in. Nothing scans for them again, so the stack is
// not held.
func leftInPlace(opDir string) {
	slog.Warn("there is no state directory to retain a compose transaction in, its journal and backups stay where they are: copy out what you need, then delete the directory", "dir", applog.Sanitize(opDir))
}

// retainOpTo is retainOpDir into the retained directory given, under the scan's
// lock budget. A nil cm has no scan, so no budget.
func (cm *ComposeManager) retainOpTo(opDir, retained string) (string, error) {
	if cm == nil {
		return retainOpDir(opDir, retained)
	}
	cm.txnMu.Lock()
	budget := cm.retainScan
	spent := budget != nil && budget.spent
	cm.txnMu.Unlock()
	if spent {
		return "", fmt.Errorf("the retained directory's lock already timed out in this scan: %w", errTxnBusy)
	}
	dest, err := retainOpDir(opDir, retained)
	if err != nil && budget != nil && errors.Is(err, errTxnBusy) {
		cm.txnMu.Lock()
		budget.spent = true
		cm.txnMu.Unlock()
	}
	return dest, err
}

// retainedDir is where recovery keeps the operation directories it could not
// settle safely, beside the transaction directory in the state directory.
// Without a state directory there is none: a relative path would put backups in
// the working directory.
func (cm *ComposeManager) retainedDir() (string, error) {
	if cm.txnDir == "" {
		return "", errNoStateDir
	}
	return filepath.Join(filepath.Dir(cm.txnDir), txnRetainedDirName), nil
}

var errNoStateDir = errors.New("there is no state directory")

// hasArmedBackup reports whether any change of an armed journal has a backup:
// the copy of a file that existed before the transaction, which a stack
// directory it created never held.
func hasArmedBackup(j *txnJournal) bool {
	for _, c := range j.Changes {
		if c.Backup != "" {
			return true
		}
	}
	return false
}

// retire removes the operation directory of a journal with nothing to restore,
// logging msg (what it is about to do) only when it removes it; a directory
// that holds kept copies is retained with its own warning.
func (cm *ComposeManager) retire(opDir, op, msg string) bool {
	retained, err := cm.retireOp(opDir)
	if err != nil {
		slog.Error("compose transaction could not be discarded", "op", op, "error", boundLog(err.Error(), logSampleBytes))
		return false
	}
	if !retained {
		slog.Warn(msg, "op", op)
	}
	return true
}
