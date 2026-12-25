package docker

import (
	"strings"
	"testing"
)

// TestValidateRequestRefusesReservedKeys pins COMPOSE-RESERVED-DISPLACED-KEYS:
// the transaction makes its asides and temp files as ".portwing-..." siblings
// of the file they protect, so a caller key with a path segment in that
// namespace could collide with one. validateRequest refuses it, folded the way
// the duplicate-key check is.
func TestValidateRequestRefusesReservedKeys(t *testing.T) {
	t.Parallel()

	const reserved = "reserved"
	tests := []struct {
		name string
		key  string
		want string
	}{
		{"displaced name", ".portwing-displaced-0123456789abcdef-0", reserved},
		{"displaced prefix alone", ".portwing-displaced-", reserved},
		{"case variant", ".PORTWING-DISPLACED-0123456789abcdef-0", reserved},
		{"displaced name in a subdirectory", "conf/.portwing-displaced-0123456789abcdef-0", reserved},
		{"displaced name as a directory", ".portwing-displaced-x/a.txt", reserved},
		{"climbing spelling", "../app/.portwing-displaced-x", reserved},
		{"staging temp name", ".portwing-0123456789ab", reserved},
		{"restore temp name", "dir/.portwing-r0123456789ab", reserved},
		{"mixed case temp name", ".PortWing-0123456789ab", reserved},
		{"dot portwing alone", ".portwing", ""},
		{"no leading dot", "portwing-displaced-x", ""},
		{"dot portwing with extension", ".portwing.yaml", ""},
		{"dot portwing in the middle", "a.portwing-x", ""},
		{"ordinary file", "compose.yaml", ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			cm, _ := stackFileRelFixture(t)
			_, err := cm.validateRequest(ComposeRequest{StackName: "app", Files: map[string]string{tt.key: "x"}})
			if tt.want == "" {
				if err != nil {
					t.Fatalf("validateRequest(%q): %v, want accepted", tt.key, err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("validateRequest(%q) = %v, want an error containing %q", tt.key, err, tt.want)
			}
		})
	}
}
