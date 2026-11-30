// SPDX-License-Identifier: MIT

package config

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

const secretFileWarning = "secret file permissions are too open"

// writeSecretFile writes content to a new file in a temp dir with exactly mode.
func writeSecretFile(t *testing.T, content string, mode os.FileMode) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "secret")
	if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(p, mode); err != nil {
		t.Fatal(err)
	}
	return p
}

// clearSecretFileEnv blanks every credential source Load reads so a case sets
// exactly one.
func clearSecretFileEnv(t *testing.T) {
	t.Helper()
	for _, name := range []string{
		"TOKEN", "DD_AGENT_SECRET", "TOKEN_FILE", "DD_AGENT_SECRET_FILE",
		"TOKEN_HASH", "TOKEN_HASH_FILE", "ENROLLMENT_TOKEN", "ENROLLMENT_TOKEN_FILE",
		"ENROLL_CODE", "ENROLL_CODE_FILE", "AUTHORIZED_KEYS", "AUTHORIZED_KEYS_FILE",
		"PRIVATE_KEY_FILE", "DRYDOCK_URL", "ALLOW_GROUP_READABLE_SECRETS", "PORTWING_METRICS_AUTH_FILE",
	} {
		t.Setenv(name, "")
	}
	t.Setenv("STATE_DIR", t.TempDir())
}

// TestSecretFilePermissionWarnings checks that every secret _FILE input warns
// about an open file but still loads it. It fails without the permission check
// because no warning is logged.
func TestSecretFilePermissionWarnings(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX permission bits")
	}
	type check func(t *testing.T, cfg *Config)
	cases := []struct {
		env     string
		content string
		extra   []string
		verify  check
	}{
		{"TOKEN_FILE", "file-secret", nil, func(t *testing.T, cfg *Config) {
			if cfg.Token != "file-secret" {
				t.Fatalf("Token = %q", cfg.Token)
			}
		}},
		{"DD_AGENT_SECRET_FILE", "file-secret", nil, func(t *testing.T, cfg *Config) {
			if cfg.Token != "file-secret" {
				t.Fatalf("Token = %q", cfg.Token)
			}
		}},
		{"ENROLLMENT_TOKEN_FILE", "enrollment-secret", []string{"TOKEN", "standard-secret"}, func(t *testing.T, cfg *Config) {
			if cfg.EnrollmentToken != "enrollment-secret" {
				t.Fatalf("EnrollmentToken = %q", cfg.EnrollmentToken)
			}
		}},
		{"PORTWING_METRICS_AUTH_FILE", "metrics-secret", []string{"TOKEN", "standard-secret"}, func(t *testing.T, cfg *Config) {
			if cfg.MetricsAuth != "metrics-secret" {
				t.Fatalf("MetricsAuth = %q", cfg.MetricsAuth)
			}
		}},
		{"ENROLL_CODE_FILE", testEnrollCode, []string{"DRYDOCK_URL", "https://drydock.example.com"}, func(t *testing.T, cfg *Config) {
			if cfg.EnrollCode != testEnrollCode {
				t.Fatalf("EnrollCode = %q", cfg.EnrollCode)
			}
		}},
	}
	for _, tc := range cases {
		for _, mode := range []struct {
			name string
			perm os.FileMode
			warn string
		}{
			{"owner only", 0o600, ""},
			{"group readable", 0o640, "group-readable"},
			{"world readable", 0o644, "world-readable"},
		} {
			t.Run(tc.env+"/"+mode.name, func(t *testing.T) {
				clearSecretFileEnv(t)
				logs := captureLogs(t)
				setEnv(t, tc.env, writeSecretFile(t, tc.content+"\n", mode.perm))
				setEnv(t, tc.extra...)
				cfg, err := Load()
				if err != nil {
					t.Fatalf("Load must still accept the file this release: %v", err)
				}
				tc.verify(t, cfg)

				out := logs.String()
				if mode.warn == "" {
					if strings.Contains(out, secretFileWarning) {
						t.Fatalf("0600 file must not warn, logs: %s", out)
					}
					return
				}
				if !strings.Contains(out, secretFileWarning) || !strings.Contains(out, mode.warn) || !strings.Contains(out, tc.env) {
					t.Fatalf("want a %s warning naming %s, logs: %s", mode.warn, tc.env, out)
				}
				if strings.Contains(out, tc.content) {
					t.Fatalf("the warning must not leak the secret, logs: %s", out)
				}
				if !strings.Contains(out, "ALLOW_GROUP_READABLE_SECRETS") {
					t.Fatalf("the warning must name the override, logs: %s", out)
				}
			})
		}
	}
}

// TestSecretFileGroupReadableOverride checks ALLOW_GROUP_READABLE_SECRETS
// silences the group-readable warning only. A world-readable file still warns.
func TestSecretFileGroupReadableOverride(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX permission bits")
	}
	for _, tc := range []struct {
		name string
		perm os.FileMode
		warn bool
	}{
		{"group readable", 0o640, false},
		{"world readable", 0o644, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			clearSecretFileEnv(t)
			logs := captureLogs(t)
			setEnv(t, "TOKEN_FILE", writeSecretFile(t, "file-secret", tc.perm), "ALLOW_GROUP_READABLE_SECRETS", "true")
			if _, err := Load(); err != nil {
				t.Fatalf("Load: %v", err)
			}
			if got := strings.Contains(logs.String(), secretFileWarning); got != tc.warn {
				t.Fatalf("warned = %v, want %v, logs: %s", got, tc.warn, logs.String())
			}
		})
	}
}

// TestSecretFileNotRegularWarns checks a directory named as a secret file is
// reported as not a regular file (the read then fails with its own error).
func TestSecretFileNotRegularWarns(t *testing.T) {
	clearSecretFileEnv(t)
	logs := captureLogs(t)
	setEnv(t, "TOKEN_FILE", t.TempDir())
	if _, err := Load(); err == nil {
		t.Fatal("reading a directory must fail")
	}
	if !strings.Contains(logs.String(), "not a regular file") {
		t.Fatalf("want a not-a-regular-file warning, logs: %s", logs.String())
	}
}

// TestTokenHashFileIsNotSecretChecked pins that a hash file, which holds no
// credential, is read without the permission warning.
func TestTokenHashFileIsNotSecretChecked(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX permission bits")
	}
	clearSecretFileEnv(t)
	logs := captureLogs(t)
	hash := "$argon2id$v=19$m=19456,t=2,p=1$c29tZXNhbHRzb21lc2FsdA$aGFzaGhhc2hoYXNoaGFzaGhhc2hoYXNoaGFzaGhhc2g"
	setEnv(t, "TOKEN_HASH_FILE", writeSecretFile(t, hash, 0o644))
	if _, err := Load(); err != nil {
		t.Fatalf("Load: %v", err)
	}
	if strings.Contains(logs.String(), secretFileWarning) {
		t.Fatalf("a hash file must not warn, logs: %s", logs.String())
	}
}
