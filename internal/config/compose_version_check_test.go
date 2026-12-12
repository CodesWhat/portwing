// SPDX-License-Identifier: MIT

package config

import (
	"strings"
	"testing"
)

func TestComposeVersionCheck(t *testing.T) {
	for _, tc := range []struct {
		value, want string
		invalid     bool
	}{
		{"", "warn", false},
		{"warn", "warn", false},
		{"require", "require", false},
		{" REQUIRE ", "require", false},
		{"Warn", "warn", false},
		{"enforce", "", true},
		{"true", "", true},
	} {
		t.Run(tc.value, func(t *testing.T) {
			t.Setenv("COMPOSE_VERSION_CHECK", tc.value)
			cfg, err := Load()
			if tc.invalid {
				if err == nil || !strings.Contains(err.Error(), "COMPOSE_VERSION_CHECK") {
					t.Fatalf("Load() error = %v, want one naming COMPOSE_VERSION_CHECK", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if cfg.ComposeVersionCheck != tc.want {
				t.Fatalf("ComposeVersionCheck = %q, want %q", cfg.ComposeVersionCheck, tc.want)
			}
		})
	}
}
