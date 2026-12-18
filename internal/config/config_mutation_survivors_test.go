// SPDX-License-Identifier: MIT

package config

import (
	"net/netip"
	"strings"
	"testing"
)

// The edge-mode ALLOWED_CIDRS warning needs both an edge-mode URL and a
// non-empty list. Either alone must stay quiet: standard mode applies the list,
// and edge mode without one has nothing to warn about.
func TestLoadEdgeCIDRWarningNeedsBothEdgeModeAndAList(t *testing.T) {
	const warning = "edge mode has no inbound API listener"

	t.Run("standard mode with a list does not warn", func(t *testing.T) {
		buf := captureLogs(t)
		t.Setenv("ALLOWED_CIDRS", "10.0.0.0/8")
		if _, err := Load(); err != nil {
			t.Fatal(err)
		}
		if strings.Contains(buf.String(), warning) {
			t.Errorf("standard mode logged the edge-mode warning:\n%s", buf.String())
		}
	})
	t.Run("edge mode without a list does not warn", func(t *testing.T) {
		buf := captureLogs(t)
		setEnv(t,
			"DRYDOCK_URL", "https://drydock.example.com",
			"PRIVATE_KEY_FILE", "/etc/portwing/agent.key",
		)
		if _, err := Load(); err != nil {
			t.Fatal(err)
		}
		if strings.Contains(buf.String(), warning) {
			t.Errorf("edge mode with no ALLOWED_CIDRS logged the warning:\n%s", buf.String())
		}
	})
}

// An IPv4-mapped prefix of exactly /96 is the whole IPv4 space, not too short
// to express, so it parses to 0.0.0.0/0 rather than being refused.
func TestParseSourcePrefixMappedSlash96IsAllIPv4(t *testing.T) {
	t.Parallel()

	got, err := parseSourcePrefix("::ffff:0:0/96")
	if err != nil {
		t.Fatalf("::ffff:0:0/96 refused: %v", err)
	}
	if want := netip.MustParsePrefix("0.0.0.0/0"); got != want {
		t.Fatalf("::ffff:0:0/96 = %v, want %v", got, want)
	}
	if _, err := parseSourcePrefix("::ffff:0:0/95"); err == nil {
		t.Fatal("::ffff:0:0/95 accepted, want the too-short refusal")
	}
}
