// SPDX-License-Identifier: MIT

package config

import (
	"strings"
	"testing"
)

func TestLoadOTLPMetricsEndpoint(t *testing.T) {
	for _, tc := range []struct {
		name string
		raw  string
		want string
		bad  bool
	}{
		{name: "disabled"},
		{name: "default path", raw: "https://collector:4318", want: "https://collector:4318/v1/metrics"},
		{name: "custom path", raw: "https://collector.example/ingest/metrics", want: "https://collector.example/ingest/metrics"},
		{name: "plaintext", raw: "http://collector", bad: true},
		{name: "missing host", raw: "https:///v1/metrics", bad: true},
		{name: "credentials", raw: "https://user@collector", bad: true},
		{name: "query", raw: "https://collector?credential=secret", bad: true},
		{name: "fragment", raw: "https://collector/#", bad: true},
		{name: "invalid URL", raw: "https://collector/%xx", bad: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("PORTWING_OTLP_METRICS_ENDPOINT", tc.raw)
			got, err := loadOTLPMetricsEndpoint()
			if tc.bad {
				if err == nil || strings.Contains(err.Error(), tc.raw) || strings.Contains(err.Error(), "secret") {
					t.Fatalf("expected an error without the endpoint value, got %v", err)
				}
				return
			}
			if err != nil || got != tc.want {
				t.Fatalf("endpoint = %q, %v, want %q", got, err, tc.want)
			}
		})
	}
}

func TestLoadConfigUsesOTLPMetricsEndpoint(t *testing.T) {
	clearSecretFileEnv(t)
	t.Setenv("TOKEN", "standard-secret")
	t.Setenv("PORTWING_OTLP_METRICS_ENDPOINT", "https://collector")
	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.OTLPMetricsEndpoint != "https://collector/v1/metrics" {
		t.Fatalf("OTLP endpoint = %q", cfg.OTLPMetricsEndpoint)
	}
}

func TestLoadConfigRejectsInvalidOTLPMetricsEndpoint(t *testing.T) {
	clearSecretFileEnv(t)
	t.Setenv("TOKEN", "standard-secret")
	t.Setenv("PORTWING_OTLP_METRICS_ENDPOINT", "http://collector")
	cfg, err := Load()
	if cfg != nil || err == nil || !strings.Contains(err.Error(), "PORTWING_OTLP_METRICS_ENDPOINT") {
		t.Fatalf("Load() returned config = %t, error = %v; want an OTLP endpoint error", cfg != nil, err)
	}
}
