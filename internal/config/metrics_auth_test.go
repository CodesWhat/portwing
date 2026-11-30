// SPDX-License-Identifier: MIT

package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestLoadMetricsAuth(t *testing.T) {
	clearSecretFileEnv(t)
	setEnv(t, "TOKEN", "standard-secret", "PORTWING_METRICS_AUTH_FILE", writeSecretFile(t, "metrics-secret\n", 0o600))
	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.MetricsAuth != "metrics-secret" {
		t.Fatalf("MetricsAuth = %q, want the trimmed file contents", cfg.MetricsAuth)
	}
}

func TestLoadMetricsAuthUnset(t *testing.T) {
	clearSecretFileEnv(t)
	setEnv(t, "TOKEN", "standard-secret")
	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.MetricsAuth != "" {
		t.Fatalf("MetricsAuth = %q, want empty when PORTWING_METRICS_AUTH_FILE is unset", cfg.MetricsAuth)
	}
}

func TestLoadMetricsAuthRefusals(t *testing.T) {
	cases := []struct {
		name string
		file func(t *testing.T) string
		want string
	}{
		{"missing file", func(t *testing.T) string { return filepath.Join(t.TempDir(), "absent") }, "reading PORTWING_METRICS_AUTH_FILE"},
		{"empty file", func(t *testing.T) string { return writeSecretFile(t, " \n", 0o600) }, "is empty"},
		{"same as TOKEN", func(t *testing.T) string { return writeSecretFile(t, "standard-secret\n", 0o600) }, "different credential than TOKEN"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			clearSecretFileEnv(t)
			setEnv(t, "TOKEN", "standard-secret", "PORTWING_METRICS_AUTH_FILE", tc.file(t))
			_, err := Load()
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("Load error = %v, want it to contain %q", err, tc.want)
			}
		})
	}
}

func TestLoadMetricsAuthIgnoredInEdgeMode(t *testing.T) {
	clearSecretFileEnv(t)
	keyFile := filepath.Join(t.TempDir(), "key.pem")
	if err := os.WriteFile(keyFile, []byte("unused"), 0o600); err != nil {
		t.Fatal(err)
	}
	logs := captureLogs(t)
	setEnv(t,
		"DRYDOCK_URL", "https://drydock.example.com",
		"PRIVATE_KEY_FILE", keyFile,
		"PORTWING_METRICS_AUTH_FILE", writeSecretFile(t, "metrics-secret\n", 0o600),
	)
	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.MetricsAuth != "" {
		t.Fatalf("MetricsAuth = %q, want it ignored in edge mode", cfg.MetricsAuth)
	}
	if !strings.Contains(logs.String(), "PORTWING_METRICS_AUTH_FILE is set but DRYDOCK_URL is also set") {
		t.Fatalf("expected an edge-mode warning, got logs: %s", logs.String())
	}
}

// A metrics credential equal to the armed enrollment credential would let the
// scraper enroll a signing key, so it is refused like a TOKEN match. The
// inline and _FILE forms of ENROLLMENT_TOKEN both count.
func TestLoadMetricsAuthRefusesEnrollmentToken(t *testing.T) {
	for _, form := range []string{"ENROLLMENT_TOKEN", "ENROLLMENT_TOKEN_FILE"} {
		t.Run(form, func(t *testing.T) {
			clearSecretFileEnv(t)
			enrollment := "enroll-secret"
			if strings.HasSuffix(form, "_FILE") {
				enrollment = writeSecretFile(t, "enroll-secret\n", 0o600)
			}
			setEnv(t, "TOKEN", "standard-secret", form, enrollment,
				"PORTWING_METRICS_AUTH_FILE", writeSecretFile(t, "enroll-secret\n", 0o600))
			_, err := Load()
			if err == nil || !strings.Contains(err.Error(), "different credential than ENROLLMENT_TOKEN") {
				t.Fatalf("Load error = %v, want it to refuse a metrics credential equal to ENROLLMENT_TOKEN", err)
			}
		})
	}

	clearSecretFileEnv(t)
	setEnv(t, "TOKEN", "standard-secret", "ENROLLMENT_TOKEN", "enroll-secret",
		"PORTWING_METRICS_AUTH_FILE", writeSecretFile(t, "scrape-secret\n", 0o600))
	if _, err := Load(); err != nil {
		t.Fatalf("a distinct metrics credential must load: %v", err)
	}
}
