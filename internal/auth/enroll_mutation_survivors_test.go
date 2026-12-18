// SPDX-License-Identifier: MIT

package auth

import (
	"crypto/sha256"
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

// scanAuthorizedKeysForBurn must classify every line on its own terms: a plain
// comment is not a burn, a key line is not a comment, and a burn line is read
// whether or not its neighbours are malformed.
func TestScanAuthorizedKeysForBurn_LineClassification(t *testing.T) {
	t.Parallel()
	digest := sha256.Sum256([]byte("expected"))
	burn := enrollmentBurnLine(digest)
	badDigest := "# " + enrollmentBurnMarker + " " + enrollmentBurnPrefix + "zz"
	noValue := "# " + enrollmentBurnMarker
	for _, tc := range []struct {
		name string
		data string
		want burnScan
	}{
		{"plain comment", "# just a note about keys", burnScan{}},
		{"lone hash", "#", burnScan{}},
		{"marker without leading hash", "x " + enrollmentBurnMarker + " " + enrollmentBurnPrefix + "00", burnScan{}},
		{"matching burn", burn, burnScan{matched: true, anyBurn: true}},
		{"enrolled key", "ed25519 AAAA enrolled:abc", burnScan{enrolledKey: true}},
		{"two field key line", "ed25519 AAAA", burnScan{}},
		{"key line with another comment", "ed25519 AAAA comment", burnScan{}},
		{"comment line mentioning enrolled", "# a enrolled:abc", burnScan{}},
		{"malformed burn then matching burn", noValue + "\n" + burn, burnScan{matched: true, malformed: true, anyBurn: true}},
		{"invalid digest then matching burn", badDigest + "\n" + burn, burnScan{matched: true, malformed: true, anyBurn: true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := scanAuthorizedKeysForBurn(tc.data, digest); got != tc.want {
				t.Fatalf("scan = %+v, want %+v", got, tc.want)
			}
		})
	}
}

// A file the creator made but that already holds bytes by the time the append
// runs (the check callback writes some) is still the creator's first line, so
// the directory entry is persisted. Moving the directory away makes that sync
// fail where it can be seen.
func TestAppendLockedLine_CreatorSyncsDirectoryEvenWhenFileHoldsBytes(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	dir := filepath.Join(root, "keys")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "authorized_keys")
	err := appendLockedLine(path, "ed25519 AAAA", func(f *os.File) error {
		if _, werr := f.WriteString("# earlier\n"); werr != nil {
			return werr
		}
		return os.Rename(dir, filepath.Join(root, "moved"))
	})
	if err == nil || !strings.Contains(err.Error(), "persisting authorized_keys directory entry") {
		t.Fatalf("err = %v, want the directory sync failure", err)
	}
}

// A failed write must not run the sync that follows, and the error it returns
// is the write's. The check hook closes the descriptor, so both the write and
// a mistaken sync would fail with the same cause; the operation in the path
// error tells them apart. This runs everywhere, unlike the /dev/full test.
func TestAppendLockedLine_WriteFailureSkipsSync(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "authorized_keys")
	err := appendLockedLine(path, "ed25519 AAAA", func(f *os.File) error {
		return f.Close()
	})
	var pathErr *os.PathError
	if !errors.As(err, &pathErr) {
		t.Fatalf("err = %v, want a path error", err)
	}
	if pathErr.Op != "write" {
		t.Fatalf("path error op = %q, want %q (a failed write must not be replaced by a sync result)", pathErr.Op, "write")
	}
}
