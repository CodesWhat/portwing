// SPDX-License-Identifier: MIT

package docker

import (
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A displaced file leaves the stack only once a whole copy of it is in the
// operation directory. Whatever fails on the way, it stays where it is.

// closeAfterSecondStat closes the file named name once it has been inspected,
// so that asking the descriptor for its identity fails. The first stat is the
// pinned open's own.
func closeAfterSecondStat(t *testing.T, named func(string) bool) {
	t.Helper()
	orig := txnFstat
	t.Cleanup(func() { txnFstat = orig })
	seen := map[*os.File]int{}
	txnFstat = func(f *os.File) (os.FileInfo, error) {
		info, err := orig(f)
		if named(f.Name()) {
			if seen[f]++; seen[f] == 2 {
				_ = f.Close()
			}
		}
		return info, err
	}
}

// atEOF runs then when the reader it wraps is drained.
type atEOF struct {
	r    io.Reader
	then func()
}

func (a atEOF) Read(p []byte) (int, error) {
	n, err := a.r.Read(p)
	if err == io.EOF {
		a.then()
	}
	return n, err
}

type writerFunc func([]byte) (int, error)

func (w writerFunc) Write(p []byte) (int, error) { return w(p) }

func TestAFailedCopyLeavesTheDisplacedFile(t *testing.T) {
	const save = "a save\n"
	for name, tc := range map[string]struct {
		fail func(t *testing.T, aside string)
		want string
		left string
	}{
		"its identity can't be read": {
			fail: func(t *testing.T, _ string) {
				closeAfterSecondStat(t, func(name string) bool { return name == "d" })
			},
			want: "bad file descriptor",
		},
		"it can't be read again from the start": {
			fail: func(t *testing.T, _ string) {
				orig := txnHashRead
				t.Cleanup(func() { txnHashRead = orig })
				txnHashRead = func(f *os.File) io.Reader { return atEOF{r: f, then: func() { _ = f.Close() }} }
			},
			want: "file already closed",
		},
		"it changes while it is copied": {
			fail: func(t *testing.T, aside string) {
				orig := txnHashRead
				t.Cleanup(func() { txnHashRead = orig })
				txnHashRead = func(f *os.File) io.Reader {
					return atEOF{r: f, then: func() { covWrite(t, aside, save+"and more\n") }}
				}
			},
			want: "changed while it was being copied",
			left: save + "and more\n",
		},
		"the copy can't take its mode": {
			fail: func(t *testing.T, _ string) {
				orig := txnKeepWriter
				t.Cleanup(func() { txnKeepWriter = orig })
				txnKeepWriter = func(f *os.File) io.Writer {
					return writerFunc(func(p []byte) (int, error) {
						n, err := f.Write(p)
						_ = f.Close()
						return n, err
					})
				}
			},
			want: "file already closed",
		},
		"the copy can't be closed": {
			fail: func(t *testing.T, _ string) {
				orig := txnFsync
				t.Cleanup(func() { txnFsync = orig })
				txnFsync = func(f *os.File) error {
					if strings.HasSuffix(f.Name(), txnDisplacedTmp) {
						return f.Close()
					}
					return orig(f)
				}
			},
			want: "file already closed",
		},
	} {
		t.Run(name, func(t *testing.T) {
			d, dir, opDir := covDisplacer(t, []stackChange{{Rel: "a", Hashed: true}}, 1)
			aside := filepath.Join(dir, "d")
			covWrite(t, aside, save)
			tc.fail(t, aside)

			res, slot, err := d.keepAside("d", "a", 1)

			if res != keepStays || slot != "" || err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("keepAside = %v, %q, %v, want it to stay over %q", res, slot, err, tc.want)
			}
			left := tc.left
			if left == "" {
				left = save
			}
			if got := readText(t, aside); got != left {
				t.Fatalf("the displaced file = %q, want %q", got, left)
			}
			if entries, _ := os.ReadDir(filepath.Join(opDir, txnDisplacedKeepDir)); len(entries) != 0 {
				t.Fatalf("a failed copy left %v", entries)
			}
		})
	}
}

// Copies that can't all be counted don't count as none: the next call counts
// again.
func TestKeptCopiesThatCantBeCountedAreCountedAgain(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads a file whatever its permission bits are")
	}
	d, _, opDir := covDisplacer(t, nil, 0)
	dir := filepath.Join(opDir, txnDisplacedKeepDir)
	covWrite(t, filepath.Join(dir, "1"), "four")
	// Listable but not searchable: the names come back and their sizes don't.
	if err := os.Chmod(dir, 0o400); err != nil { // #nosec G302 -- the test takes search permission away.
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) }) // #nosec G302 -- restore private directory access.

	err := d.loadKept(dir)

	if err == nil || !strings.Contains(err.Error(), "counting the kept copies") || d.keptLoaded {
		t.Fatalf("loadKept = %v (loaded %v), want an error and nothing counted", err, d.keptLoaded)
	}
	if err := os.Chmod(dir, 0o700); err != nil { // #nosec G302 -- restore private directory access.
		t.Fatal(err)
	}
	if err := d.loadKept(dir); err != nil || d.keptCount != 1 || d.keptBytes != 4 {
		t.Fatalf("loadKept = %v, %d copies of %d bytes, want 1 of 4", err, d.keptCount, d.keptBytes)
	}
}

// A save made during a rollback whose copy fails stays in the stack with the
// journal pending, and the next recovery moves it out.
func TestASaveThatCantBeCopiedKeepsTheJournalPending(t *testing.T) {
	for name, tc := range map[string]struct {
		fail func(t *testing.T) (undo func())
		want string
	}{
		"the displaced entry can't be identified": {
			fail: func(t *testing.T) func() {
				orig := txnFstat
				closeAfterSecondStat(t, func(name string) bool { return strings.Contains(name, displacedPrefix) })
				return func() { txnFstat = orig }
			},
			want: "bad file descriptor",
		},
		"the copy can't be closed": {
			fail: func(*testing.T) func() {
				orig := txnFsync
				txnFsync = func(f *os.File) error {
					if strings.HasSuffix(f.Name(), txnDisplacedTmp) {
						return f.Close()
					}
					return orig(f)
				}
				return func() { txnFsync = orig }
			},
			want: "file already closed",
		},
	} {
		t.Run(name, func(t *testing.T) {
			stacks, state := journalFixture(t)
			cm := journalManager(stacks, state)
			var txn stackTxn
			if err := applyJournalRequest(cm, &txn); err != nil {
				t.Fatal(err)
			}
			setBeforeDisplace(t, func(rel string) {
				if rel == "conf/keep.txt" {
					writeStackFile(t, stacks, rel, "a save\n")
				}
			})
			undo := tc.fail(t)
			t.Cleanup(undo)
			logs := captureWarnings(t)

			txn.rollback()

			setBeforeDisplace(t, func(string) {})
			undo()
			asides, err := filepath.Glob(filepath.Join(stacks, "app", "conf", displacedPrefix+"*"))
			if err != nil || len(asides) != 1 || readText(t, asides[0]) != "a save\n" {
				t.Fatalf("asides = %v (%v), want the save still in the stack:\n%s", asides, err, logs)
			}
			if len(opDirs(t, state)) != 1 || !strings.Contains(logs.String(), tc.want) {
				t.Fatalf("want the journal pending over %q, op dirs %v:\n%s", tc.want, opDirs(t, state), logs)
			}

			journalManager(stacks, state)

			if _, err := os.Lstat(asides[0]); err == nil || len(opDirs(t, state)) != 0 {
				t.Fatalf("the next recovery left the aside (%v) or the journal %v:\n%s", err, opDirs(t, state), logs)
			}
			copies, err := filepath.Glob(filepath.Join(state, txnRetainedDirName, "*", txnDisplacedKeepDir, "[0-9]"))
			if err != nil || len(copies) != 1 || readText(t, copies[0]) != "a save\n" {
				t.Fatalf("retained copies = %v (%v), want the save:\n%s", copies, err, logs)
			}
		})
	}
}
