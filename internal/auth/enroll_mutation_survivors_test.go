// SPDX-License-Identifier: MIT

package auth

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"
)

// Not parallel: captures the default logger.
func TestEnroller_ClearDeadlineWarningOnlyOnFailure(t *testing.T) {
	const warning = "clearing enrollment body read deadline"
	for _, tc := range []struct {
		name      string
		clearErr  error
		wantWarns bool
	}{
		{"clear succeeds", nil, false},
		{"clear fails", errors.New("simulated clear failure"), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logs := captureSlog(t)
			e, _, _ := setupEnroller(t, "expected")
			writer := newEnrollmentDeadlineWriter()
			writer.clearErr = tc.clearErr
			_, b64 := genPubKeyB64(t)
			req := httptest.NewRequest(http.MethodPost, "/api/portwing/enroll", enrollBody(t, "expected", b64))
			e.ServeHTTP(writer, req)
			if writer.Code != http.StatusOK {
				t.Fatalf("status = %d, want 200", writer.Code)
			}
			if got := strings.Contains(logs(), warning); got != tc.wantWarns {
				t.Fatalf("warning logged = %v, want %v: %q", got, tc.wantWarns, logs())
			}
		})
	}
}

// A failed registry reload after the key is written is logged, a good one is
// not. The enrollment succeeds either way.
func TestEnroller_RegistryReloadFailureLogged(t *testing.T) {
	const warning = "enrollment: registry reload failed"
	t.Run("reload works", func(t *testing.T) {
		logs := captureSlog(t)
		e, _, _ := setupEnroller(t, "expected")
		if code := enrollOnce(t, e, "expected"); code != http.StatusOK {
			t.Fatalf("status = %d, want 200", code)
		}
		if out := logs(); strings.Contains(out, warning) {
			t.Fatalf("warned although the reload worked: %q", out)
		}
	})
	t.Run("reload fails", func(t *testing.T) {
		logs := captureSlog(t)
		e, _, _ := setupEnroller(t, "expected")
		e.registry = NewKeyRegistry(filepath.Join(t.TempDir(), "missing-authorized_keys"))
		if code := enrollOnce(t, e, "expected"); code != http.StatusOK {
			t.Fatalf("status = %d, want 200", code)
		}
		if out := logs(); !strings.Contains(out, warning) {
			t.Fatalf("no warning although the reload failed: %q", out)
		}
	})
}

func TestNeedsLeadingNewline(t *testing.T) {
	t.Parallel()
	open := func(t *testing.T, content string) *os.File {
		t.Helper()
		path := filepath.Join(t.TempDir(), "authorized_keys")
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		f, err := os.Open(path)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = f.Close() })
		return f
	}
	for _, tc := range []struct {
		name    string
		content string
		want    bool
	}{
		{"empty file", "", false},
		{"ends in newline", "ed25519 AAAA\n", false},
		{"single newline", "\n", false},
		{"unterminated", "ed25519 AAAA", true},
		{"single byte", "x", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := needsLeadingNewline(open(t, tc.content)); got != tc.want {
				t.Fatalf("needsLeadingNewline(%q) = %v, want %v", tc.content, got, tc.want)
			}
		})
	}
	t.Run("stat failure answers true", func(t *testing.T) {
		t.Parallel()
		f := open(t, "ed25519 AAAA\n")
		if err := f.Close(); err != nil {
			t.Fatal(err)
		}
		if !needsLeadingNewline(f) {
			t.Fatal("a file that cannot be inspected must get the leading newline")
		}
	})
}

// A failed write is reported with its own cause, not with the result of a
// later sync. /dev/full accepts the open and refuses every write with ENOSPC.
func TestAppendLockedLine_WriteFailureKeepsItsCause(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("needs /dev/full")
	}
	if _, err := os.Stat("/dev/full"); err != nil {
		t.Skipf("no /dev/full: %v", err)
	}
	err := appendLockedLine("/dev/full", "ed25519 AAAA", nil)
	if !errors.Is(err, syscall.ENOSPC) {
		t.Fatalf("err = %v, want it to wrap ENOSPC", err)
	}
}
