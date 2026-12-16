// SPDX-License-Identifier: MIT

package docker

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/sys/unix"
)

// FuzzRetainedStack feeds arbitrary bytes to retainedStack as the journal of a
// retained operation directory. The directory sits on disk, so what is in it
// is input: retention reads its journal to learn which stack it protects, and
// that read has to stay bounded and never hand back a name the stacks
// directory can't hold. Nothing may panic, and three properties hold.
//
// A plain journal file gives the folded stack of its own field when it is
// within the size limit, has the journal version and names a path inside the
// stacks directory (validRel), and nothing otherwise. A journal of exactly the
// limit is read and one byte more is refused. A journal that is a symlink, a
// directory, a FIFO or missing is not read at all. And whatever name comes back
// is itself a valid path inside the stacks directory.
//
// The size limit is lowered for the run so the boundary is cheap to reach.
//
// The file is self-contained on purpose: ClusterFuzzLite lifts only the
// _test.go file that holds the Fuzz function into a package build.
func FuzzRetainedStack(f *testing.F) {
	const limit = 1024
	orig := txnMaxJournal
	txnMaxJournal = limit
	f.Cleanup(func() { txnMaxJournal = orig })

	f.Fuzz(func(t *testing.T, journal []byte, shape uint8) {
		retained := t.TempDir()
		opDir := filepath.Join(retained, "op")
		if err := os.MkdirAll(opDir, 0o700); err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(opDir, txnJournalName)
		data := journal
		readable := true
		switch shape % 8 {
		case 0: // as given
		case 1: // padded with JSON white space to exactly the limit
			data = padJournal(journal, limit)
		case 2: // one byte over the limit
			data = padJournal(journal, limit+1)
		case 3: // a symlink to a journal
			target := filepath.Join(retained, "elsewhere.json")
			if err := os.WriteFile(target, journal, 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(target, path); err != nil {
				t.Fatal(err)
			}
			readable = false
		case 4: // a directory
			if err := os.Mkdir(path, 0o700); err != nil {
				t.Fatal(err)
			}
			readable = false
		case 5: // a FIFO, which a blocking open would hang on
			if err := unix.Mkfifo(path, 0o600); err != nil {
				t.Skipf("no FIFO here: %v", err)
			}
			readable = false
		case 6: // missing
			readable = false
		case 7: // a dangling symlink
			if err := os.Symlink(filepath.Join(retained, "nowhere.json"), path); err != nil {
				t.Fatal(err)
			}
			readable = false
		}
		if readable {
			if err := os.WriteFile(path, data, 0o600); err != nil {
				t.Fatal(err)
			}
		}

		got := retainedStack(retained, "op")
		want := ""
		if readable {
			want = referenceRetainedStack(data, limit)
		}
		if got != want {
			t.Fatalf("retainedStack = %q, want %q (shape %d, %d bytes)\njournal: %q", got, want, shape%8, len(data), data)
		}
		if got != "" && !validRel(got) {
			t.Fatalf("retainedStack returned %q, which is not a path inside the stacks directory\njournal: %q", got, data)
		}
	})
}

// padJournal returns journal followed by spaces up to size bytes, or journal
// alone when it is already longer.
func padJournal(journal []byte, size int) []byte {
	if len(journal) >= size {
		return journal
	}
	return append(append(make([]byte, 0, size), journal...), strings.Repeat(" ", size-len(journal))...)
}

// referenceRetainedStack is the plain reading retainedStack must agree with for
// the content of a regular journal file.
func referenceRetainedStack(data []byte, limit int) string {
	if len(data) > limit {
		return ""
	}
	var j struct {
		Version int    `json:"version"`
		Own     string `json:"own"`
	}
	if json.Unmarshal(data, &j) != nil || j.Version != txnJournalVersion || !validRel(j.Own) {
		return ""
	}
	return foldStackKey(j.Own)
}
