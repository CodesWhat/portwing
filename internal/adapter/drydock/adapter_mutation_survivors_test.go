// SPDX-License-Identifier: MIT

package drydock

import (
	"context"
	"errors"
	"testing"
)

func TestOnConnectCancellationPreventsSyncAndReplay(t *testing.T) {
	t.Parallel()
	a := NewAdapter(nil, "agent", AgentInfo{})
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	sender := &collectingSender{}
	if err := a.OnConnect(ctx, sender); !errors.Is(err, context.Canceled) {
		t.Fatalf("OnConnect: %v, want context.Canceled", err)
	}
	if len(sender.sent) != 0 {
		t.Fatalf("sent frames after cancellation: %v", sender.sent)
	}
}

// A lone lead byte (no earlier ASCII to walk past) still counts as an
// incomplete character, so the loop must reach i == len(b).
func TestIncompleteUTF8SuffixWholeInputIsTheCharacter(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		in   []byte
		want int
	}{
		{"lone 2-byte lead", []byte{0xc3}, 1},
		{"lone 3-byte lead", []byte{0xe2}, 1},
		{"whole 3-byte prefix", []byte{0xe2, 0x82}, 2},
		{"whole 4-byte prefix", []byte{0xf0, 0x9f, 0x98}, 3},
	}
	for _, tc := range cases {
		if got := incompleteUTF8Suffix(tc.in); got != tc.want {
			t.Errorf("%s: incompleteUTF8Suffix(%x) = %d, want %d", tc.name, tc.in, got, tc.want)
		}
	}
}
