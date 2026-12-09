// SPDX-License-Identifier: MIT

package config

import (
	"slices"
	"strings"
	"testing"
)

func TestLoadCapabilitySwitches(t *testing.T) {
	for _, tc := range []struct {
		value       string
		want        bool
		wantInvalid bool
	}{
		{"", false, false},
		{"true", true, false},
		{"TRUE", true, false},
		{"1", true, false},
		{"yes", true, false},
		{"false", false, false},
		{"0", false, false},
		{"no", false, false},
		{"maybe", false, true},
		{"ture", false, true},
		{"2", false, true},
	} {
		for _, name := range []string{"DISABLE_EXEC", "DISABLE_COMPOSE"} {
			t.Run(name+"="+tc.value, func(t *testing.T) {
				t.Setenv(name, tc.value)
				cfg, err := Load()
				if tc.wantInvalid {
					if err == nil || !strings.Contains(err.Error(), name) {
						t.Fatalf("Load() error = %v, want one naming %s", err, name)
					}
					return
				}
				if err != nil {
					t.Fatal(err)
				}
				got, other := cfg.DisableExec, cfg.DisableCompose
				if name == "DISABLE_COMPOSE" {
					got, other = other, got
				}
				if got != tc.want || other {
					t.Fatalf("%s=%q: got %v (other %v), want %v", name, tc.value, got, other, tc.want)
				}
			})
		}
	}
}

func TestDisabledCapabilities(t *testing.T) {
	for _, tc := range []struct {
		cfg  Config
		want []string
	}{
		{Config{}, nil},
		{Config{DisableExec: true}, []string{"exec"}},
		{Config{DisableCompose: true}, []string{"compose"}},
		{Config{DisableExec: true, DisableCompose: true}, []string{"exec", "compose"}},
	} {
		if got := tc.cfg.DisabledCapabilities(); !slices.Equal(got, tc.want) {
			t.Errorf("DisabledCapabilities(%+v) = %v, want %v", tc.cfg, got, tc.want)
		}
	}
}
