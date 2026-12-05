// SPDX-License-Identifier: MIT

package config

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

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

func TestSecretFilePermissions(t *testing.T) {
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
			want string
		}{
			{"owner only", 0o600, ""},
			{"group readable", 0o640, "group-readable"},
			{"world readable", 0o644, "world-readable"},
		} {
			t.Run(tc.env+"/"+mode.name, func(t *testing.T) {
				clearSecretFileEnv(t)
				setEnv(t, tc.env, writeSecretFile(t, tc.content+"\n", mode.perm))
				setEnv(t, tc.extra...)
				cfg, err := Load()
				if mode.want == "" {
					if err != nil {
						t.Fatalf("Load: %v", err)
					}
					tc.verify(t, cfg)
					return
				}
				if err == nil || !strings.Contains(err.Error(), mode.want) || !strings.Contains(err.Error(), tc.env) {
					t.Fatalf("Load error = %v, want %s and %s", err, mode.want, tc.env)
				}
				if strings.Contains(err.Error(), tc.content) {
					t.Fatal("Load error exposed the credential")
				}
			})
		}
	}
}

func TestSecretFileGroupReadableOverride(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX permission bits")
	}
	for _, tc := range []struct {
		name string
		perm os.FileMode
		want string
	}{
		{"group readable", 0o640, ""},
		{"world readable", 0o644, "world-readable"},
		{"group writable", 0o620, "group/world-writable"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			clearSecretFileEnv(t)
			setEnv(t, "TOKEN_FILE", writeSecretFile(t, "file-secret", tc.perm), "ALLOW_GROUP_READABLE_SECRETS", "true")
			cfg, err := Load()
			if tc.want == "" {
				if err != nil || cfg.Token != "file-secret" {
					t.Fatalf("Load did not read the group-readable file: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("Load error = %v, want %s", err, tc.want)
			}
		})
	}
}

func TestSecretFileRejectsDirectory(t *testing.T) {
	clearSecretFileEnv(t)
	setEnv(t, "TOKEN_FILE", t.TempDir(), "ALLOW_GROUP_READABLE_SECRETS", "true")
	if _, err := Load(); err == nil || !strings.Contains(err.Error(), "not a regular file") {
		t.Fatalf("Load error = %v, want not a regular file", err)
	}
}

func TestTokenHashFileIsNotSecretChecked(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX permission bits")
	}
	clearSecretFileEnv(t)
	hash := "$argon2id$v=19$m=19456,t=2,p=1$c29tZXNhbHRzb21lc2FsdA$aGFzaGhhc2hoYXNoaGFzaGhhc2hoYXNoaGFzaGhhc2g"
	setEnv(t, "TOKEN_HASH_FILE", writeSecretFile(t, hash, 0o644))
	if _, err := Load(); err != nil {
		t.Fatalf("Load: %v", err)
	}
}
