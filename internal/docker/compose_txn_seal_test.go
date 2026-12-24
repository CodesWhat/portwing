// SPDX-License-Identifier: MIT

package docker

import (
	"os"
	"testing"
)

// writeSealed writes a hand-made journal with its checksum, so recovery reads
// past it to whatever the test is about.
func writeSealed(t *testing.T, path string, data []byte) {
	t.Helper()
	if err := os.WriteFile(path, sealJournal(data), 0o600); err != nil {
		t.Fatal(err)
	}
}

// readSealed returns the JSON of a journal file, failing on a bad checksum.
func readSealed(t *testing.T, path string) []byte {
	t.Helper()
	file, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	data, err := openJournal(file)
	if err != nil {
		t.Fatalf("%s: %v", path, err)
	}
	return data
}
