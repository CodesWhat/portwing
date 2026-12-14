// SPDX-License-Identifier: MIT

package docker

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

// FuzzReadComposeOwner writes arbitrary bytes as a scratch directory's
// owner.json and reads it back the way the startup sweep does. The sweep trusts
// the answer to decide whether a build is still running, so an accepted record
// has to be one the sweep may act on: a process group above 1 (0 is the
// caller's own group and 1 is init, and kill(-1, ...) would reach everything)
// that an independent decode of the same bytes agrees on. A record that is
// refused leaves composeOwnerAlive reporting no process and no group, which it
// does before any signal is sent, so that check is made here without risk. A
// record that is accepted is not passed to composeOwnerAlive, which would probe
// whatever pid the fuzzer chose. Nothing may panic.
//
// The file is self-contained on purpose: ClusterFuzzLite lifts only the
// _test.go file that holds the Fuzz function into a package build.
func FuzzReadComposeOwner(f *testing.F) {
	dir := f.TempDir()
	opDir := filepath.Join(dir, "op")
	if err := os.Mkdir(opDir, 0o750); err != nil {
		f.Fatal(err)
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		f.Fatal(err)
	}
	f.Cleanup(func() { _ = root.Close() })
	ownerPath := filepath.Join(opDir, composeOwnerFile)

	f.Fuzz(func(t *testing.T, data []byte) {
		if err := os.WriteFile(ownerPath, data, 0o600); err != nil {
			t.Fatal(err)
		}
		owner, ok := readComposeOwner(root, "op")
		if !ok {
			if owner != (composeOwner{}) {
				t.Fatalf("refused record came back with content %+v\ninput: %q", owner, data)
			}
			if pgid, alive := composeOwnerAlive(root, "op"); pgid != 0 || alive {
				t.Fatalf("refused record reported group %d alive=%v\ninput: %q", pgid, alive, data)
			}
			return
		}
		if owner.PGID <= 1 {
			t.Fatalf("accepted process group %d\ninput: %q", owner.PGID, data)
		}
		if len(data) > maxComposeOwnerBytes {
			t.Fatalf("accepted a %d byte record, over the %d byte cap", len(data), maxComposeOwnerBytes)
		}
		var again composeOwner
		if err := json.Unmarshal(data, &again); err != nil || again != owner {
			t.Fatalf("accepted %+v but an independent decode gives %+v (%v)\ninput: %q", owner, again, err, data)
		}
	})
}
