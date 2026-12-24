// SPDX-License-Identifier: MIT

package sandbox

import (
	"bytes"
	"encoding/json"
	"path/filepath"
	"testing"
)

// FuzzDecodeComposeExecPolicy feeds arbitrary bytes to the decoder of the
// policy the compose-exec launcher reads from descriptor 3. The policy is the
// whole confinement. A decoded policy has to come back the same after a round
// trip through its own encoding, and one that passes Validate (which the
// sandbox runs before it restricts anything) has to be one it can grant as
// written: every path absolute, no inherited descriptor below 3 (stdio) and
// none named twice. Nothing may panic.
//
// The file is self-contained on purpose: ClusterFuzzLite lifts only the
// _test.go file that holds the Fuzz function into a package build.
func FuzzDecodeComposeExecPolicy(f *testing.F) {
	f.Fuzz(func(t *testing.T, data []byte) {
		p, err := DecodePolicy(bytes.NewReader(data))
		if err != nil {
			return
		}
		first, err := json.Marshal(p)
		if err != nil {
			t.Fatalf("an accepted policy does not encode: %v", err)
		}
		again, err := DecodePolicy(bytes.NewReader(first))
		if err != nil {
			t.Fatalf("an accepted policy does not decode again: %v\nencoded: %s", err, first)
		}
		second, err := json.Marshal(again)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(first, second) {
			t.Fatalf("policy changed across a round trip:\nfirst:  %s\nsecond: %s", first, second)
		}

		if p.Validate() != nil {
			return
		}
		for name, paths := range map[string][]string{
			"read_exec":    p.ReadExec,
			"read":         p.Read,
			"read_write":   p.ReadWrite,
			"unix_sockets": p.UnixSockets,
		} {
			for _, path := range paths {
				if path == "" || !filepath.IsAbs(path) {
					t.Fatalf("accepted %s path %q that is not absolute\ninput: %q", name, path, data)
				}
			}
		}
		seen := map[int]bool{}
		if p.StatusFD != 0 {
			if p.StatusFD < 3 {
				t.Fatalf("accepted status_fd %d\ninput: %q", p.StatusFD, data)
			}
			seen[p.StatusFD] = true
		}
		for name, fds := range map[string][]int{"read_exec_fds": p.ReadExecFDs, "read_fds": p.ReadFDs, "read_write_fds": p.ReadWriteFDs} {
			for _, fd := range fds {
				if fd < 3 {
					t.Fatalf("accepted %s descriptor %d, which is not an inherited one\ninput: %q", name, fd, data)
				}
				if seen[fd] {
					t.Fatalf("accepted descriptor %d named twice\ninput: %q", fd, data)
				}
				seen[fd] = true
			}
		}
	})
}
