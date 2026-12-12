// SPDX-License-Identifier: MIT

package main

import (
	"bytes"
	"encoding/json"
	"path/filepath"
	"testing"
)

// FuzzDecodeComposeExecPolicy feeds arbitrary bytes to the decoder of the
// policy the compose-exec launcher reads from descriptor 3. The policy is the
// whole confinement, and the launcher applies whatever it accepts, so an
// accepted policy has to be one the sandbox would grant as written: every path
// absolute, no inherited descriptor below 3 (stdio), and the same policy again
// after a round trip through its own encoding. Nothing may panic.
//
// The file is self-contained on purpose: ClusterFuzzLite lifts only the
// _test.go file that holds the Fuzz function into a package build.
func FuzzDecodeComposeExecPolicy(f *testing.F) {
	f.Fuzz(func(t *testing.T, data []byte) {
		p, err := decodePolicy(data)
		if err != nil {
			return
		}
		if err := p.Validate(); err != nil {
			t.Fatalf("accepted a policy that fails Validate: %v\ninput: %q", err, data)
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
		for name, fds := range map[string][]int{"read_fds": p.ReadFDs, "read_write_fds": p.ReadWriteFDs} {
			for _, fd := range fds {
				if fd >= 0 && fd <= 2 {
					t.Fatalf("accepted %s descriptor %d, which is stdio\ninput: %q", name, fd, data)
				}
				if fd < 0 {
					t.Fatalf("accepted %s descriptor %d, which is negative\ninput: %q", name, fd, data)
				}
			}
		}

		first, err := json.Marshal(p)
		if err != nil {
			t.Fatalf("an accepted policy does not encode: %v", err)
		}
		again, err := decodePolicy(first)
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
	})
}
