// SPDX-License-Identifier: MIT

package drydock

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/codeswhat/portwing/internal/adapter"
	"github.com/codeswhat/portwing/internal/protocol"
)

type bulkInventoryRecorder struct {
	t     *testing.T
	fail  string
	err   error
	types []string
}

func (r *bulkInventoryRecorder) SendTypedMessage(typ string, _ any) error {
	r.t.Fatalf("inventory frame %s used the control path", typ)
	return nil
}

func (r *bulkInventoryRecorder) SendBulkTypedMessage(_ context.Context, typ string, _ any) error {
	r.types = append(r.types, typ)
	if typ == r.fail {
		return r.err
	}
	return nil
}

func TestOnContainerRefreshBulkSend(t *testing.T) {
	t.Parallel()
	added := protocol.TypeDDContainerAdded
	updated := protocol.TypeDDContainerUpdated
	removed := protocol.TypeDDContainerRemoved
	sendErr := errors.New("connection closed")
	for _, tc := range []struct {
		name   string
		fail   string
		cancel bool
		frames []string
		err    error
	}{
		{name: "all frames", frames: []string{added, updated, removed, removed}},
		{name: "stop on add failure", fail: added, frames: []string{added}, err: sendErr},
		{name: "stop on update failure", fail: updated, frames: []string{added, updated}, err: sendErr},
		{name: "stop on removal failure", fail: removed, frames: []string{added, updated, removed}, err: sendErr},
		{name: "cancelled before send", cancel: true, err: context.Canceled},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := NewAdapter(nil, "test", AgentInfo{})
			sender := &bulkInventoryRecorder{t: t, fail: tc.fail, err: sendErr}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			if tc.cancel {
				cancel()
			}
			err := a.OnContainerRefresh(ctx, sender,
				[]adapter.Container{{ID: "new"}},
				[]adapter.Container{{ID: "updated"}},
				[]adapter.Container{{ID: "removed-1"}, {ID: "removed-2"}},
			)
			if !errors.Is(err, tc.err) || !slices.Equal(sender.types, tc.frames) {
				t.Fatalf("sent %v, returned %v, want %v and %v", sender.types, err, tc.frames, tc.err)
			}
		})
	}
}

func TestOnContainerRefreshUsesTypedSenderFallback(t *testing.T) {
	t.Parallel()
	a := NewAdapter(nil, "test", AgentInfo{})
	sender := &collectingSender{}
	diff := []adapter.Container{{ID: "web"}}
	if err := a.OnContainerRefresh(t.Context(), sender, diff, diff, diff); err != nil {
		t.Fatal(err)
	}
	want := []string{protocol.TypeDDContainerAdded, protocol.TypeDDContainerUpdated, protocol.TypeDDContainerRemoved}
	if !slices.Equal(sender.sent, want) {
		t.Fatalf("sent %v, want %v", sender.sent, want)
	}
}
