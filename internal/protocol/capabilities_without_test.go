// SPDX-License-Identifier: MIT

package protocol

import (
	"slices"
	"testing"
)

func TestWithoutCapabilities(t *testing.T) {
	in := []string{"compose", "exec", "metrics", "events"}
	for _, tc := range []struct {
		name string
		drop []string
		want []string
	}{
		{"nothing to drop returns the list", nil, in},
		{"drops one", []string{CapExec}, []string{"compose", "metrics", "events"}},
		{"drops both", []string{CapExec, CapCompose}, []string{"metrics", "events"}},
		{"unknown name is ignored", []string{"nope"}, in},
		{"case-sensitive", []string{"EXEC"}, in},
	} {
		t.Run(tc.name, func(t *testing.T) {
			orig := slices.Clone(in)
			if got := WithoutCapabilities(in, tc.drop...); !slices.Equal(got, tc.want) {
				t.Fatalf("got %v, want %v", got, tc.want)
			}
			if !slices.Equal(in, orig) {
				t.Fatalf("input mutated: %v", in)
			}
		})
	}
}
