// SPDX-License-Identifier: MIT

package config

import (
	"strings"
	"testing"
)

func TestComposeSandbox(t *testing.T) {
	for _, tc := range []struct {
		value, want string
		invalid     bool
	}{
		{"", "auto", false},
		{"auto", "auto", false},
		{"required", "required", false},
		{"off", "off", false},
		{" REQUIRED ", "required", false},
		{"Off", "off", false},
		{"on", "", true},
		{"true", "", true},
		{"warn", "", true},
	} {
		t.Run(tc.value, func(t *testing.T) {
			t.Setenv("COMPOSE_SANDBOX", tc.value)
			cfg, err := Load()
			if tc.invalid {
				if err == nil || !strings.Contains(err.Error(), "COMPOSE_SANDBOX") {
					t.Fatalf("Load() error = %v, want one naming COMPOSE_SANDBOX", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if cfg.ComposeSandbox != tc.want {
				t.Fatalf("ComposeSandbox = %q, want %q", cfg.ComposeSandbox, tc.want)
			}
		})
	}
}

func TestComposeSSHAgent(t *testing.T) {
	for _, tc := range []struct {
		value, want string
		invalid     bool
	}{
		{"", "deny", false},
		{"deny", "deny", false},
		{"allow", "allow", false},
		{" ALLOW ", "allow", false},
		{"yes", "", true},
		{"true", "", true},
		{"auto", "", true},
	} {
		t.Run(tc.value, func(t *testing.T) {
			t.Setenv("COMPOSE_SSH_AGENT", tc.value)
			cfg, err := Load()
			if tc.invalid {
				if err == nil || !strings.Contains(err.Error(), "COMPOSE_SSH_AGENT") {
					t.Fatalf("Load() error = %v, want one naming COMPOSE_SSH_AGENT", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if cfg.ComposeSSHAgent != tc.want {
				t.Fatalf("ComposeSSHAgent = %q, want %q", cfg.ComposeSSHAgent, tc.want)
			}
		})
	}
}
