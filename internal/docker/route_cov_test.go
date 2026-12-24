// SPDX-License-Identifier: MIT

package docker

import "testing"

// The caller never passes an empty segment (it rejects "/v/" first), but the
// helper stays correct on its own: no version text is not a version.
func TestIsVersionSegmentRejectsEmpty(t *testing.T) {
	if isVersionSegment("") {
		t.Fatal("an empty segment must not read as a version")
	}
	for _, seg := range []string{"1.44", "5.0.0-rc1", "4.9"} {
		if !isVersionSegment(seg) {
			t.Fatalf("isVersionSegment(%q) = false, want true", seg)
		}
	}
}
