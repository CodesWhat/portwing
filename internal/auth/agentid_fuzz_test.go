// SPDX-License-Identifier: MIT

package auth

import (
	"bytes"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// agentIDShape is the whole accepted grammar of an agent ID: one to 64
// lowercase ASCII letters, digits or hyphens.
var agentIDShape = regexp.MustCompile(`^[a-z0-9-]{1,64}$`)

// FuzzLoadOrCreateAgentID writes arbitrary bytes as the persisted agent-id
// file and loads it the way startup does. The ID is the audience every
// signature is bound to, so a corrupt or hostile file must never be accepted as
// one, and must never be silently replaced by a fresh ID. The target checks
// that:
//
//   - loading never panics;
//   - ValidateAgentID accepts exactly the documented grammar;
//   - a load succeeds only when the first 66 bytes of the file, trimmed of
//     surrounding whitespace, are a valid ID, and returns that text;
//   - every other file is a hard error that returns no ID;
//   - the file itself is never rewritten, on success or on error.
//
// The file is self-contained on purpose: ClusterFuzzLite lifts only the
// _test.go file that holds the Fuzz function into a package build.
func FuzzLoadOrCreateAgentID(f *testing.F) {
	f.Add([]byte("0123456789abcdef0123456789abcdef\n"))
	f.Add([]byte("0123456789abcdef0123456789abcdef"))
	f.Add([]byte("edge-1\n"))
	f.Add([]byte("  edge-1  \r\n"))
	f.Add([]byte("a"))
	f.Add([]byte("-"))
	f.Add([]byte(strings.Repeat("a", 64) + "\n"))
	f.Add([]byte(strings.Repeat("a", 64)))
	f.Add([]byte(strings.Repeat("a", 65)))
	f.Add([]byte(strings.Repeat("a", 64) + "\n\n"))
	f.Add([]byte(strings.Repeat("a", 64) + "\nx"))
	f.Add([]byte(strings.Repeat("a", 64) + "      "))
	f.Add([]byte("Edge-1\n"))
	f.Add([]byte("edge_1\n"))
	f.Add([]byte("edge.1\n"))
	f.Add([]byte("edge 1\n"))
	f.Add([]byte("edge-1\nedge-2\n"))
	f.Add([]byte("edge\x00-1\n"))
	f.Add([]byte("../etc/passwd\n"))
	f.Add([]byte("édge\n"))
	f.Add([]byte("١٢\n"))
	f.Add([]byte(" edge-1 "))
	f.Add([]byte("\xef\xbb\xbfedge-1\n"))
	f.Add([]byte("\xff\xfe"))
	f.Add([]byte("\n"))
	f.Add([]byte(""))
	f.Add([]byte(nil))

	f.Fuzz(func(t *testing.T, content []byte) {
		// The inner t's TempDir is removed when this iteration ends. A directory
		// per iteration under the outer one would live until the whole run ends
		// and fill the disk on a long -fuzztime.
		dir := t.TempDir()
		path := filepath.Join(dir, AgentIDFileName)
		if err := os.WriteFile(path, content, 0o600); err != nil {
			t.Fatal(err)
		}

		head := content
		if len(head) > MaxAgentIDLength+2 {
			head = head[:MaxAgentIDLength+2]
		}
		want := strings.TrimSpace(string(head))

		if got := ValidateAgentID(want) == nil; got != agentIDShape.MatchString(want) {
			t.Fatalf("ValidateAgentID(%q) accepted = %v, grammar says %v", want, got, !got)
		}

		id, err := LoadOrCreateAgentID(dir)

		after, readErr := os.ReadFile(path)
		if readErr != nil {
			t.Fatalf("agent-id file gone after load: %v", readErr)
		}
		if !bytes.Equal(after, content) {
			t.Fatalf("agent-id file rewritten: %q -> %q", content, after)
		}

		if agentIDShape.MatchString(want) {
			if err != nil || id != want {
				t.Fatalf("valid file %q: id = %q, err = %v, want %q", content, id, err, want)
			}
			return
		}
		if err == nil || id != "" {
			t.Fatalf("invalid file %q accepted: id = %q, err = %v", content, id, err)
		}
	})
}
