// SPDX-License-Identifier: MIT

package edge

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"testing"

	"github.com/codeswhat/portwing/internal/protocol"
)

// legacyStreamEncode is the encoder the stream path used before
// appendStreamMessage: base64 string, then json.Marshal of the struct.
func legacyStreamEncode(t *testing.T, requestID, sessionID string, chunk []byte) []byte {
	t.Helper()
	b, err := json.Marshal(protocol.StreamMessage{
		RequestID: requestID,
		SessionID: sessionID,
		Data:      base64.StdEncoding.EncodeToString(chunk),
	})
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestAppendStreamMessageMatchesLegacyEncoder(t *testing.T) {
	binary := make([]byte, 256)
	for i := range binary {
		binary[i] = byte(i)
	}
	cases := []struct {
		name      string
		requestID string
		sessionID string
		chunk     []byte
	}{
		{"plain", "req-1", "", []byte("hello")},
		{"empty chunk", "req-1", "", nil},
		{"empty chunk empty slice", "req-1", "", []byte{}},
		{"eof final frame", "req-1", "", []byte{}},
		{"no ids", "", "", []byte("x")},
		{"both ids", "req-1", "sess-9", []byte("x")},
		{"session only", "", "sess-9", []byte("xy")},
		{"quote and backslash", `r"q\1`, `s"\`, []byte("a")},
		{"html chars", "a<b>&c", "<s>", []byte("a")},
		{"control chars", "a\nb\tc\x00\x1f\x7f", "\r\b\f", []byte("a")},
		{"unicode", "req-é-日本", "😀", []byte("a")},
		{"line separators", "a b c", "", []byte("a")},
		{"invalid utf8", "a\xffb\xc0", "\xed\xa0\x80", []byte("a")},
		{"binary data", "req-1", "", binary},
		{"padding 1", "r", "", []byte("ab")},
		{"padding 2", "r", "", []byte("a")},
		{"large", "req-1", "", bytes.Repeat([]byte{0xde, 0xad, 0xbe}, 20000)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			want := legacyStreamEncode(t, tc.requestID, tc.sessionID, tc.chunk)
			got := appendStreamMessage(nil, tc.requestID, tc.sessionID, tc.chunk)
			if !bytes.Equal(got, want) {
				t.Fatalf("stream message bytes differ\n got: %.200s\nwant: %.200s", got, want)
			}
			// Full wire frame: the envelope as the pump writes it.
			wantEnv, err := json.Marshal(protocol.Envelope{Type: protocol.TypeStream, Data: json.RawMessage(want)})
			if err != nil {
				t.Fatal(err)
			}
			gotEnv, err := json.Marshal(protocol.Envelope{Type: protocol.TypeStream, Data: json.RawMessage(got)})
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(gotEnv, wantEnv) {
				t.Fatalf("envelope bytes differ")
			}
			// Appending to a non-nil dst keeps its prefix.
			pre := []byte("xx")
			if out := appendStreamMessage(pre, tc.requestID, tc.sessionID, tc.chunk); !bytes.Equal(out[2:], want) || string(out[:2]) != "xx" {
				t.Fatalf("append to non-nil dst differs")
			}
		})
	}
}

func TestSendStreamChunkToQueuesIdenticalEnvelope(t *testing.T) {
	ch := make(chan protocol.Envelope, 1)
	state := &outboundQueueState{}
	c := &Client{}
	target := outboundTarget{ch: ch, state: state}
	chunk := []byte("payload \x00\xff")
	if err := c.sendStreamChunkTo(context.Background(), target, "req<1>", "", chunk); err != nil {
		t.Fatal(err)
	}
	env := <-ch
	want := legacyStreamEncode(t, "req<1>", "", chunk)
	if env.Type != protocol.TypeStream || !bytes.Equal(env.Data, want) {
		t.Fatalf("queued %s %s, want stream %s", env.Type, env.Data, want)
	}
}
