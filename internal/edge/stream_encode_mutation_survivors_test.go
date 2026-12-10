// SPDX-License-Identifier: MIT

package edge

import (
	"bytes"
	"testing"
)

// Each character encoding/json escapes in a string has to take the escaping
// path on its own. Each id is that character alone: a mutated check that
// misses it would otherwise be covered for by the plain letters around it
// taking the escaping path, and the output would still match json.Marshal.
func TestAppendStreamMessageEscapesEachSpecialCharacter(t *testing.T) {
	t.Parallel()

	for _, c := range []string{"\"", "\x5c", "<", ">", "&", "\n", "\x7f", " "} {
		id := c
		got := appendStreamMessage(nil, id, id, []byte("payload"))
		want := legacyStreamEncode(t, id, id, []byte("payload"))
		if !bytes.Equal(got, want) {
			t.Errorf("id %q:\n got %s\nwant %s", id, got, want)
		}
	}
}
