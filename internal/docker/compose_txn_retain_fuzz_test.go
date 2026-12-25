// SPDX-License-Identifier: MIT

package docker

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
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
// within the size limit, ends in the checksum of its JSON, has the journal
// version and names a path inside the stacks directory (validRel), and nothing
// otherwise. A file within the limit that fails the checksum is reported as
// refused, and only that. A journal of exactly the limit is read and one byte
// more is not. A journal that is a symlink, a directory, a FIFO or missing is
// not read at all. And whatever name comes back is itself a valid path inside
// the stacks directory.
//
// shape picks what is on disk. The journal is sealed with its checksum, as
// every journal the agent writes is, unless shape&8 is set.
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
		sealed := shape&8 == 0
		// overhead is what sealing adds to the JSON.
		overhead := 0
		if sealed {
			overhead = len("\nsha256:\n") + 2*sha256.Size
		}
		body := journal
		readable := true
		switch shape % 8 {
		case 0: // as given
		case 1: // padded with JSON white space to a file of exactly the limit
			body = padJournal(journal, limit-overhead)
		case 2: // one byte over the limit
			body = padJournal(journal, limit+1-overhead)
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
		data := body
		if sealed {
			data = sealJournal(slices.Clip(body))
		}
		if readable {
			if err := os.WriteFile(path, data, 0o600); err != nil {
				t.Fatal(err)
			}
		}

		got, refused := retainedStack(retained, "op")
		want, wantRefused := "", false
		if readable {
			want, wantRefused = referenceRetainedStack(data, limit)
		}
		if got != want || refused != wantRefused {
			t.Fatalf("retainedStack = %q, %t, want %q, %t (shape %d, %d bytes)\njournal: %q", got, refused, want, wantRefused, shape%16, len(data), data)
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
// the content of a regular journal file: the JSON ends at the first newline and
// the rest is its checksum line.
func referenceRetainedStack(file []byte, limit int) (stack string, refused bool) {
	if len(file) > limit {
		return "", false
	}
	data, sum, _ := bytes.Cut(file, []byte{'\n'})
	if string(sum) != fmt.Sprintf("sha256:%x\n", sha256.Sum256(data)) {
		return "", true
	}
	var j struct {
		Version int    `json:"version"`
		Own     string `json:"own"`
	}
	if json.Unmarshal(data, &j) != nil || j.Version != txnJournalVersion || !validRel(j.Own) {
		return "", false
	}
	return foldStackKey(j.Own), false
}
