// SPDX-License-Identifier: MIT

package docker

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const mutDigest = "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

// ociLayoutPath strips a trailing digest and tag, including when the value is
// nothing but the suffix and when the character before the separator matters.
func TestOCILayoutPathStripsDigestAndTagAtTheEdges(t *testing.T) {
	for _, tc := range []struct{ in, want string }{
		{"/lay@" + mutDigest, "/lay"},
		{"@" + mutDigest, ""},
		{"/lay:v1", "/lay"},
		{":v1", ""},
		{"/lay", "/lay"},
		{"/lay:@" + mutDigest, "/lay:"},
		{"/lay:two words", "/lay"},
		{"/lay@notadigest", "/lay@notadigest"},
	} {
		if got := ociLayoutPath(tc.in); got != tc.want {
			t.Errorf("ociLayoutPath(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestIsWindowsDrivePathEdges(t *testing.T) {
	for _, tc := range []struct {
		p     string
		colon int
		want  bool
	}{
		{"C:/", 1, true},
		{"c:\\x", 1, true},
		{"a:/x", 1, true},
		{"z:/x", 1, true},
		{"A:/x", 1, true},
		{"Z:/x", 1, true},
		{"`:/x", 1, false},
		{"{:/x", 1, false},
		{"@:/x", 1, false},
		{"[:/x", 1, false},
		{"C:", 1, false},
		{"C:x", 1, false},
		{"C:/x", 2, false},
		{"C:/x", 0, false},
	} {
		if got := isWindowsDrivePath(tc.p, tc.colon); got != tc.want {
			t.Errorf("isWindowsDrivePath(%q, %d) = %v, want %v", tc.p, tc.colon, got, tc.want)
		}
	}
}

// An entry is parsed as CSV first, so a quoted pair is read as the attribute
// it spells, not as text with quote marks in it.
func TestLocalCacheEntryReadsQuotedCSV(t *testing.T) {
	if !localCacheEntry(`"type=local",src=/x`, "src") {
		t.Error(`"type=local",src=/x is a local cache import`)
	}
	if localCacheEntry(`"type=local",dest=/x`, "src") {
		t.Error("a dest= entry is not a src= one")
	}
	if localCacheEntry(`type=registry,src=/x`, "src") {
		t.Error("a registry cache is not local")
	}
	// A comma inside a quoted value belongs to that value, not to a new pair.
	if localCacheEntry(`type=local,"dest=a,src=b"`, "src") {
		t.Error("a src=b inside a quoted field is not a src attribute")
	}
	if localCacheEntry("", "src") {
		t.Error("an empty entry is not local")
	}
}

func sparseFile(t *testing.T, path string, size int64) {
	t.Helper()
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Truncate(size); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestRegularFileWithinCapAtTheExactLimit(t *testing.T) {
	dir := t.TempDir()
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = root.Close() })
	g := &composeGuard{projectDir: dir, root: dir, stack: root}
	at := filepath.Join(dir, "at.yaml")
	over := filepath.Join(dir, "over.yaml")
	sparseFile(t, at, guardMaxFileBytes)
	sparseFile(t, over, guardMaxFileBytes+1)
	if !g.regularFileWithinCap(at) {
		t.Error("a file of exactly the cap was refused")
	}
	if g.regularFileWithinCap(over) {
		t.Error("a file one byte over the cap was accepted")
	}
	if g.regularFileWithinCap(dir) {
		t.Error("a directory is not a regular file")
	}
	if g.regularFileWithinCap(filepath.Join(dir, "missing")) {
		t.Error("a missing file was accepted")
	}
}

func TestCheckOpenedFilesSizeCapAtTheExactLimit(t *testing.T) {
	for _, tc := range []struct {
		name    string
		size    int64
		refused bool
	}{
		{"at the cap", guardMaxFileBytes, false},
		{"one over", guardMaxFileBytes + 1, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir, err := filepath.EvalSymlinks(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			sparseFile(t, filepath.Join(dir, "inc.yaml"), tc.size)
			root, err := os.OpenRoot(dir)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = root.Close() })
			g := &composeGuard{projectDir: dir, root: dir, stack: root}
			g.refs = []guardRef{{kind: refIncludePath, value: "inc.yaml"}}
			err = g.checkOpenedFiles()
			if tc.refused != (err != nil) {
				t.Fatalf("checkOpenedFiles = %v, refused want %v", err, tc.refused)
			}
			if tc.refused && !strings.Contains(err.Error(), "larger than the size limit") {
				t.Fatalf("err = %v", err)
			}
		})
	}
}
