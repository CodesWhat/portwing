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
// directory can't hold. Nothing may panic, and these properties hold.
//
// A plain journal file within the size limit that ends in the checksum of its
// JSON gives the cleaned stacks directory with the folded own when the JSON has
// the journal version, a usable own (validRel) and an absolute stacks directory.
// Any other journal leaves the directory counting as its own: over the limit (a
// journal of exactly the limit is read and one byte more is not), a failed
// checksum, not JSON, another version, no usable own or absolute stacks
// directory, a symlink, a directory or a FIFO. So does a missing journal beside a
// backup, while a directory with at most its marker has nothing to protect.
// Whatever own comes back is a valid path inside the stacks directory.
//
// shape picks what is on disk. The low three bits pick the journal, shape&8
// leaves off the checksum every journal the agent writes has, shape&16 adds the
// marker and shape&32 a backup.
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
		for bit, name := range map[uint8]string{16: txnRetainedMarkerName, 32: "0001.bak"} {
			if shape&bit == 0 {
				continue
			}
			if err := os.WriteFile(filepath.Join(opDir, name), journal, 0o600); err != nil {
				t.Fatal(err)
			}
		}
		body := journal
		readable, missing := true, false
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
			readable, missing = false, true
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

		got := retainedStack(retained, "op")
		want := retainedKey{op: "op"}
		switch {
		case readable:
			want = referenceRetainedStack(data, limit)
		case missing && shape&32 == 0:
			want = retainedKey{}
		}
		if got != want {
			t.Fatalf("retainedStack = %+v, want %+v (shape %d, %d bytes)\njournal: %q", got, want, shape%64, len(data), data)
		}
		if got.own != "" && !validRel(got.own) {
			t.Fatalf("retainedStack returned %q, which is not a path inside the stacks directory\njournal: %q", got.own, data)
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
func referenceRetainedStack(file []byte, limit int) retainedKey {
	unknown := retainedKey{op: "op"}
	data, sum, _ := bytes.Cut(file, []byte{'\n'})
	if len(file) > limit || string(sum) != fmt.Sprintf("sha256:%x\n", sha256.Sum256(data)) {
		return unknown
	}
	// One field at a time: a problem with any of them leaves the stack unknown.
	var version struct {
		Version int `json:"version"`
	}
	var own struct {
		Own string `json:"own"`
	}
	var stacks struct {
		Dir string `json:"stacksDir"`
	}
	for _, field := range []any{&version, &own, &stacks} {
		if json.Unmarshal(data, field) != nil {
			return unknown
		}
	}
	if version.Version != txnJournalVersion || !validRel(own.Own) || !strings.HasPrefix(stacks.Dir, "/") {
		return unknown
	}
	return retainedKey{stacksDir: filepath.Clean(stacks.Dir), own: foldStackKey(own.Own)}
}
