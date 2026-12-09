// SPDX-License-Identifier: MIT

package drydock

import (
	"encoding/json"
	"slices"
	"testing"
)

func TestBuildAckPayloadOmitsDisabledCapabilities(t *testing.T) {
	for _, tc := range []struct {
		name     string
		disabled []string
		missing  []string
	}{
		{"none", nil, nil},
		{"exec", []string{"exec"}, []string{"exec"}},
		{"compose", []string{"compose"}, []string{"compose"}},
		{"both", []string{"exec", "compose"}, []string{"exec", "compose"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := NewSSEBroadcaster(fakeContainerProvider{}, "v-test", AgentInfo{DisabledCapabilities: tc.disabled})
			var payload ackPayload
			if err := json.Unmarshal(b.buildAckPayload(), &payload); err != nil {
				t.Fatal(err)
			}
			for _, c := range []string{"compose", "exec", "metrics", "events"} {
				if want := !slices.Contains(tc.missing, c); slices.Contains(payload.Data.Capabilities, c) != want {
					t.Fatalf("capabilities %v: %q present = %v, want %v", payload.Data.Capabilities, c, !want, want)
				}
			}
		})
	}
}
