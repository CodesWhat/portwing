// SPDX-License-Identifier: MIT

package config

import (
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

func TestLoadAuditBufferSizeBound(t *testing.T) {
	for _, tc := range []struct {
		name    string
		value   string
		want    int
		wantErr bool
	}{
		{"default", "", 256, false},
		{"disabled", "0", 0, false},
		{"at the maximum", strconv.Itoa(MaxAuditBufferSize), MaxAuditBufferSize, false},
		{"one over the maximum", strconv.Itoa(MaxAuditBufferSize + 1), 0, true},
		{"far over the maximum", "2147483647", 0, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("AUDIT_BUFFER_SIZE", tc.value)
			cfg, err := Load()
			if tc.wantErr {
				if err == nil {
					t.Fatal("expected an error for an oversized AUDIT_BUFFER_SIZE")
				}
				if !strings.Contains(err.Error(), "AUDIT_BUFFER_SIZE must be at most 65536") {
					t.Fatalf("unexpected error: %v", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if cfg.AuditBufferSize != tc.want {
				t.Fatalf("AuditBufferSize = %d, want %d", cfg.AuditBufferSize, tc.want)
			}
		})
	}
}

func TestGetURLSchemeIsCaseInsensitive(t *testing.T) {
	for _, tc := range []struct{ url, want string }{
		{"WS://host", "ws"}, {"Ws://host", "ws"}, {"WSS://host", "wss"},
		{"HTTP://host", "http"}, {"HTTPS://host", "https"}, {"ftp://host", "ftp"},
	} {
		if got := getURLScheme(tc.url); got != tc.want {
			t.Errorf("getURLScheme(%q) = %q, want %q", tc.url, got, tc.want)
		}
	}
}

// An uppercase plaintext scheme must hit the same refusal as the lowercase one.
func TestLoadRefusesPlaintextControllerURLAnyCase(t *testing.T) {
	for _, u := range []string{"ws://controller:3000", "WS://controller:3000", "Ws://controller:3000", "HTTP://controller:3000"} {
		t.Run(u, func(t *testing.T) {
			t.Setenv("DRYDOCK_URL", u)
			t.Setenv("TOKEN", "tok")
			t.Setenv("PRIVATE_KEY_FILE", filepath.Join(t.TempDir(), "agent.key"))
			_, err := Load()
			if err == nil || !strings.Contains(err.Error(), "refusing plaintext controller URL") {
				t.Fatalf("Load() error = %v, want plaintext refusal", err)
			}
		})
	}
}
