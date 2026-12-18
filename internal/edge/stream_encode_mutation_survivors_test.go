// SPDX-License-Identifier: MIT

package edge

import (
	"bytes"
	"encoding/base64"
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

// The frame is sized once up front so base64 is written straight into it. A
// mis-sized estimate still produces the right bytes but forces append to grow
// the buffer past the capacity it was made with. The capacity is the fixed
// template, both ids, the encoded payload and 8 bytes of slack.
func TestAppendStreamMessageSizesBufferOnce(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name      string
		requestID string
		sessionID string
		chunk     []byte
	}{
		{"both ids", "request-id-0123456789", "session-id-abcdefghij", bytes.Repeat([]byte("x"), 300)},
		{"request id only", "request-id-0123456789", "", bytes.Repeat([]byte("y"), 300)},
		{"session id only", "", "session-id-abcdefghij", bytes.Repeat([]byte("z"), 300)},
		{"long chunk", "r", "s", bytes.Repeat([]byte("q"), 4096)},
	}
	for _, tc := range cases {
		got := appendStreamMessage(nil, tc.requestID, tc.sessionID, tc.chunk)
		want := len(`{"requestId":,"sessionId":,"data":""}`) + len(tc.requestID) + len(tc.sessionID) +
			base64.StdEncoding.EncodedLen(len(tc.chunk)) + 8
		if cap(got) != want {
			t.Errorf("%s: cap = %d, want %d (len %d)", tc.name, cap(got), want, len(got))
		}
	}
}

// Plain printable ASCII, a space included, is copied straight into the buffer.
// The escaping path goes through json.Marshal, which allocates, so a space
// routed there is caught by the allocation count even though the bytes match.
func TestAppendJSONStringCopiesSpaceWithoutMarshal(t *testing.T) {
	dst := make([]byte, 0, 64)
	allocs := testing.AllocsPerRun(20, func() {
		_ = appendJSONString(dst[:0], "a b c")
	})
	if allocs != 0 {
		t.Errorf("appendJSONString of a space-separated id allocated %v times, want 0", allocs)
	}
	if got := string(appendJSONString(nil, "a b c")); got != `"a b c"` {
		t.Errorf("got %s", got)
	}
}
