// SPDX-License-Identifier: MIT

package config

// config_mutant_enroll_test.go targets the Gremlins mutants that survived, or
// were never covered, around first-start enrollment, the Docker socket probe
// and the TLS_CLIENT_CA guard. Each test names the mutants it kills.

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/codeswhat/portwing/internal/auth"
)

// TestEnrollCodeLengthBounds pins both ends of the accepted length. It kills
// the CONDITIONALS_BOUNDARY mutants at enroll.go:40:15 (`<` to `<=` rejects a
// 20-character code) and enroll.go:40:47 (`>` to `>=` rejects a 128-character
// code), plus the negations on the same comparisons.
func TestEnrollCodeLengthBounds(t *testing.T) {
	for _, tc := range []struct {
		name string
		n    int
		ok   bool
	}{
		{"one below min", enrollCodeMinLen - 1, false},
		{"min", enrollCodeMinLen, true},
		{"mid", 64, true},
		{"max", enrollCodeMaxLen, true},
		{"one above max", enrollCodeMaxLen + 1, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			code := strings.Repeat("a", tc.n)
			t.Setenv("ENROLL_CODE", code)
			t.Setenv("ENROLL_CODE_FILE", "")
			got, err := loadEnrollCode()
			if tc.ok {
				if err != nil || got != code {
					t.Fatalf("loadEnrollCode(len %d) = %q, %v; want accepted", tc.n, got, err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), "characters") {
				t.Fatalf("loadEnrollCode(len %d) err = %v; want a length refusal", tc.n, err)
			}
		})
	}
}

// TestIsEnrollCodeRuneBoundaries probes each edge of every accepted range and
// the rune just outside it. It kills the CONDITIONALS_BOUNDARY and
// CONDITIONALS_NEGATION mutants on the character-class comparisons that
// enroll.go:45 held as a bodiless `case` (reported as not covered); the
// comparisons now live in isEnrollCodeRune, so they are covered and killed
// here.
func TestIsEnrollCodeRuneBoundaries(t *testing.T) {
	accepted := "azAZ09_-mM5"
	rejected := "`{@[/: !.é\x00"
	for _, r := range accepted {
		if !isEnrollCodeRune(r) {
			t.Errorf("isEnrollCodeRune(%q) = false, want true", r)
		}
	}
	for _, r := range rejected {
		if isEnrollCodeRune(r) {
			t.Errorf("isEnrollCodeRune(%q) = true, want false", r)
		}
	}
}

// TestEnrollCodeRejectsEachBoundaryNeighbour checks the same boundaries through
// loadEnrollCode, so a refusal (not just the predicate) is pinned.
func TestEnrollCodeRejectsEachBoundaryNeighbour(t *testing.T) {
	pad := strings.Repeat("a", enrollCodeMinLen)
	for _, bad := range []string{"`", "{", "@", "[", "/", ":", "."} {
		t.Setenv("ENROLL_CODE", pad+bad)
		t.Setenv("ENROLL_CODE_FILE", "")
		if _, err := loadEnrollCode(); err == nil || !strings.Contains(err.Error(), "letters, digits") {
			t.Errorf("code ending in %q: err = %v, want a character-set refusal", bad, err)
		}
	}
	for _, good := range []string{"a", "z", "A", "Z", "0", "9", "_", "-"} {
		t.Setenv("ENROLL_CODE", pad+good)
		t.Setenv("ENROLL_CODE_FILE", "")
		if got, err := loadEnrollCode(); err != nil || got != pad+good {
			t.Errorf("code ending in %q: got %q, %v; want accepted", good, got, err)
		}
	}
}

// TestEnrollPlaintextSchemeWarning pins which controller schemes log the
// "enrollment code over a plaintext scheme" warning. It kills the negations at
// config.go:198:50 (`scheme == "http"`) and config.go:198:70 (`scheme == "ws"`):
// negating either stops the warning for that scheme, and negating either also
// makes https and wss warn.
func TestEnrollPlaintextSchemeWarning(t *testing.T) {
	for _, tc := range []struct {
		scheme string
		warn   bool
	}{
		{"http", true},
		{"ws", true},
		{"https", false},
		{"wss", false},
	} {
		t.Run(tc.scheme, func(t *testing.T) {
			logs := captureLogs(t)
			setEnv(t,
				"DRYDOCK_URL", tc.scheme+"://drydock.example.com",
				"STATE_DIR", t.TempDir(),
				"ENROLL_CODE", testEnrollCode,
				"ALLOW_INSECURE_EDGE_URL", "true",
				"ALLOW_INSECURE_ENROLLMENT", "true",
				"TLS_SKIP_VERIFY", "",
			)
			if _, err := Load(); err != nil {
				t.Fatalf("Load: %v", err)
			}
			got := strings.Contains(logs.String(), "enrollment code over a plaintext scheme")
			if got != tc.warn {
				t.Fatalf("plaintext warning logged = %v, want %v; logs: %s", got, tc.warn, logs.String())
			}
		})
	}
}

// TestEnrollNoWarningWhenKeyConfirmed kills the negation at config.go:197:20
// (`enrolled.code != ""`). The first start enrolls over a plaintext scheme and
// warns; after the key is confirmed the code is ignored, so a restart that
// still has a plaintext URL must not warn about sending it.
func TestEnrollNoWarningWhenKeyConfirmed(t *testing.T) {
	dir := t.TempDir()
	setEnv(t,
		"DRYDOCK_URL", "ws://drydock.local",
		"STATE_DIR", dir,
		"ENROLL_CODE", testEnrollCode,
		"ALLOW_INSECURE_EDGE_URL", "true",
		"ALLOW_INSECURE_ENROLLMENT", "true",
		"TLS_SKIP_VERIFY", "",
	)

	first := captureLogs(t)
	cfg, err := Load()
	if err != nil {
		t.Fatalf("first start: %v", err)
	}
	if !strings.Contains(first.String(), "enrollment code over a plaintext scheme") {
		t.Fatalf("first start must warn, logs: %s", first.String())
	}
	if err := auth.ConfirmEnrolledKey(cfg.EnrollMarkerPath); err != nil {
		t.Fatal(err)
	}

	second := captureLogs(t)
	t.Setenv("ENROLL_CODE", "")
	if _, err := Load(); err != nil {
		t.Fatalf("restart: %v", err)
	}
	if strings.Contains(second.String(), "enrollment code") {
		t.Fatalf("confirmed key must not warn about the code, logs: %s", second.String())
	}
}

// TestEnrollCodeWithoutDrydockURLWarning kills the negation at
// config.go:205:23 (`drydockURL == ""`). The "ENROLL_CODE is set but
// DRYDOCK_URL is not" warning belongs to standard mode only: edge mode with an
// explicit key (which ignores the code) must stay quiet.
func TestEnrollCodeWithoutDrydockURLWarning(t *testing.T) {
	t.Run("standard mode warns", func(t *testing.T) {
		logs := captureLogs(t)
		setEnv(t, "DRYDOCK_URL", "", "TOKEN", "standard-mode-secret", "ENROLL_CODE", testEnrollCode, "ENROLL_CODE_FILE", "")
		if _, err := Load(); err != nil {
			t.Fatalf("Load: %v", err)
		}
		if !strings.Contains(logs.String(), "ENROLL_CODE is set but DRYDOCK_URL is not") {
			t.Fatalf("standard mode must warn, logs: %s", logs.String())
		}
	})
	t.Run("edge mode with explicit key stays quiet", func(t *testing.T) {
		logs := captureLogs(t)
		setEnv(t,
			"DRYDOCK_URL", "https://drydock.example.com",
			"PRIVATE_KEY_FILE", filepath.Join(t.TempDir(), "agent.key"),
			"ENROLL_CODE", testEnrollCode,
			"ENROLL_CODE_FILE", "",
		)
		if _, err := Load(); err != nil {
			t.Fatalf("Load: %v", err)
		}
		if strings.Contains(logs.String(), "DRYDOCK_URL is not") {
			t.Fatalf("edge mode must not log the standard-mode warning, logs: %s", logs.String())
		}
	})
}

// TestLoadClientCAAcceptedWithNativeStandardTLS is the success half of the
// TLS_CLIENT_CA guard. It kills the negations at config.go:282:55
// (`tlsCert == ""`) and config.go:282:71 (`tlsKey == ""`): while cert and key
// are both set, the guard may not fire, and the refusal-only tests cannot tell
// because the other operands are already true there.
func TestLoadClientCAAcceptedWithNativeStandardTLS(t *testing.T) {
	setEnv(t,
		"DRYDOCK_URL", "",
		"TOKEN", "standard-mode-secret",
		"TOKEN_HASH", "",
		"TLS_CERT", "server.crt",
		"TLS_KEY", "server.key",
		"TLS_CLIENT_CA", "client-ca.pem",
	)
	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.TLSClientCA != "client-ca.pem" {
		t.Fatalf("TLSClientCA = %q, want client-ca.pem", cfg.TLSClientCA)
	}
}

// TestDockerSocketCandidates kills the negation at config.go:483:10
// (`home != ""`). detectDockerSocket cannot kill it on a machine that has
// /var/run/docker.sock (every CI runner), because that path wins before any
// HOME-derived one, so the candidate list is checked directly.
func TestDockerSocketCandidates(t *testing.T) {
	t.Run("no home", func(t *testing.T) {
		got := dockerSocketCandidates("")
		want := []string{"/var/run/docker.sock", "/run/docker.sock"}
		if strings.Join(got, "|") != strings.Join(want, "|") {
			t.Fatalf("candidates = %v, want %v", got, want)
		}
	})
	t.Run("with home", func(t *testing.T) {
		got := dockerSocketCandidates("/home/op")
		want := []string{
			"/var/run/docker.sock",
			"/home/op/.docker/run/docker.sock",
			"/home/op/.orbstack/run/docker.sock",
			"/run/docker.sock",
		}
		if strings.Join(got, "|") != strings.Join(want, "|") {
			t.Fatalf("candidates = %v, want %v", got, want)
		}
	})
}

// TestRequestHostBracketed covers the bracketed-host path of requestHost after
// it dropped its `end < 0` comparison (config mutant hosts.go:110:10, which
// could not be killed: the index of "]" in a string that starts with "[" is
// never 0, so `<` and `<=` were equivalent). The cases pin the unterminated,
// empty and trailing-garbage forms so strings.Cut keeps the same contract.
func TestRequestHostBracketed(t *testing.T) {
	for _, tc := range []struct {
		in   string
		host string
		ok   bool
	}{
		{"[::1]", "::1", true},
		{"[::1]:8080", "::1", true},
		{"[::1]:", "::1", true},
		{"[::1", "", false},
		{"[]", "", false},
		{"[]:80", "", false},
		{"[::1]x", "", false},
		{"[::1]:80a", "", false},
		{"[::1]:1234567", "", false},
	} {
		host, ok := requestHost(tc.in)
		if host != tc.host || ok != tc.ok {
			t.Errorf("requestHost(%q) = %q, %v; want %q, %v", tc.in, host, ok, tc.host, tc.ok)
		}
	}
}
