// SPDX-License-Identifier: MIT

package docker

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// buildCommand is handed an env file that exists while ClearEnvFile is set.
// Execute removes the file first, so only a direct call sees that state. The
// flag has to win. Kills the INVERT_LOGICAL mutant at compose.go:1144:71
// (`!req.ClearEnvFile && err == nil` as `||`), which lets an existing file
// through whenever the lookup succeeds.
func TestBuildCommandClearEnvFileSkipsAnExistingEnvFile(t *testing.T) {
	t.Parallel()

	cm := newIsolationManager(t, "app")
	stack := filepath.Join(cm.stacksDir, "app")
	if err := os.WriteFile(filepath.Join(stack, "compose.yaml"), []byte("services: {}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(stack, ".env.drydock"), []byte("A=b\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	for _, tt := range []struct {
		name  string
		clear bool
		want  bool
	}{
		{name: "kept without clearEnvFile", clear: false, want: true},
		{name: "skipped with clearEnvFile", clear: true, want: false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			cmd, err := cm.buildCommand(context.Background(), ComposeRequest{
				Operation:    "up",
				StackName:    "app",
				ClearEnvFile: tt.clear,
			})
			if err != nil {
				t.Fatalf("buildCommand: %v", err)
			}
			if got := slices.Contains(cmd.Args, "--env-file"); got != tt.want {
				t.Fatalf("--env-file present = %v, want %v in %v", got, tt.want, cmd.Args)
			}
		})
	}
}

// A timeout is only reported when the parent is still live AND the request's
// own deadline is what expired. Kills the INVERT_LOGICAL mutant at
// deadline.go:172:25 (`&&` as `||`), which wraps any error while the parent is
// live, and any error once the deadline has passed.
func TestWrapDeadlineNeedsLiveParentAndExpiredDeadline(t *testing.T) {
	t.Parallel()

	base := errors.New("read failed")

	expired, cancelExpired := context.WithTimeout(context.Background(), time.Nanosecond)
	defer cancelExpired()
	<-expired.Done()

	live, cancelLive := context.WithCancel(context.Background())
	defer cancelLive()

	canceledParent, cancelParent := context.WithCancel(context.Background())
	cancelParent()

	t.Run("live parent and expired deadline wraps", func(t *testing.T) {
		t.Parallel()

		var timeout *TimeoutError
		err := wrapDeadline(context.Background(), expired, time.Second, base)
		if !errors.As(err, &timeout) || !errors.Is(err, base) {
			t.Fatalf("err = %v, want a TimeoutError around %v", err, base)
		}
	})
	t.Run("live parent and unexpired deadline passes through", func(t *testing.T) {
		t.Parallel()

		err := wrapDeadline(context.Background(), live, time.Second, base)
		var timeout *TimeoutError
		if !errors.Is(err, base) || errors.As(err, &timeout) {
			t.Fatalf("err = %v, want the original error untouched", err)
		}
	})
	t.Run("canceled parent and expired deadline passes through", func(t *testing.T) {
		t.Parallel()

		err := wrapDeadline(canceledParent, expired, time.Second, base)
		var timeout *TimeoutError
		if !errors.Is(err, base) || errors.As(err, &timeout) {
			t.Fatalf("err = %v, want the original error untouched", err)
		}
	})
}

type scriptedReadCloser struct {
	n   int
	err error
}

func (r scriptedReadCloser) Read([]byte) (int, error) { return r.n, r.err }
func (r scriptedReadCloser) Close() error             { return nil }

// Only a real read failure is eligible for the timeout wrap. A successful read
// and a clean EOF must come back as they are even once the deadline has passed.
// Kills the INVERT_LOGICAL mutant at deadline.go:188:16
// (`err != nil && !errors.Is(err, io.EOF)` as `||`), which wraps both.
func TestDeadlineBodyReadWrapsOnlyRealFailures(t *testing.T) {
	t.Parallel()

	expired, cancel := context.WithTimeout(context.Background(), time.Nanosecond)
	defer cancel()
	<-expired.Done()

	body := func(rc scriptedReadCloser) *deadlineBody {
		return &deadlineBody{
			ReadCloser: rc,
			parent:     context.Background(),
			ctx:        expired,
			cancel:     func() {},
			d:          time.Second,
		}
	}
	buf := make([]byte, 4)

	if n, err := body(scriptedReadCloser{n: 3}).Read(buf); n != 3 || err != nil {
		t.Fatalf("successful read = (%d, %v), want (3, nil)", n, err)
	}
	if n, err := body(scriptedReadCloser{err: io.EOF}).Read(buf); n != 0 || !errors.Is(err, io.EOF) {
		t.Fatalf("EOF read = (%d, %v), want (0, EOF)", n, err)
	} else {
		var timeout *TimeoutError
		if errors.As(err, &timeout) {
			t.Fatalf("EOF was wrapped as a timeout: %v", err)
		}
	}

	failure := errors.New("connection reset")
	_, err := body(scriptedReadCloser{err: failure}).Read(buf)
	var timeout *TimeoutError
	if !errors.As(err, &timeout) || !errors.Is(err, failure) {
		t.Fatalf("failed read err = %v, want a TimeoutError around %v", err, failure)
	}
}

// A major or minor that overflows int still comes back from Atoi as a huge
// number alongside an error. The version must be rejected, not read as a newer
// API. Kills the INVERT_LOGICAL mutants at logs.go:59:9 and logs.go:59:28,
// which each let the major error through when the minor parses.
func TestResponseLogFormatRejectsOverflowedVersionParts(t *testing.T) {
	t.Parallel()

	const raw = "application/vnd.docker.raw-stream"
	huge := strings.Repeat("9", 40)
	for _, tt := range []struct {
		name, version string
	}{
		{"overflowed major", "v" + huge + ".42"},
		{"overflowed minor", "v1." + huge},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			if got := responseLogFormat(raw, tt.version); got != logFormatAuto {
				t.Fatalf("format for %q = %d, want %d (auto)", tt.version, got, logFormatAuto)
			}
		})
	}
}

// A spelling that doesn't normalize to the supplied registry is skipped, and
// the ones after it are still honored. Kills the INVERT_LOOPCTRL mutant at
// compose_registry_config.go:441:4, which stops at the first unrelated one.
func TestNewRegistryConfigDir_SpellingsAfterAnUnrelatedOneStillGetThePin(t *testing.T) {
	t.Setenv("TMPDIR", t.TempDir())
	dir, cleanup, err := newRegistryConfigDir(t.TempDir(), writeOperatorConfig(t, `{"credsStore":"s"}`), "reg.example.com", "Other.Example.COM", "Reg.Example.COM")
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	cfg := decodeConfig(t, mustReadFile(t, filepath.Join(dir, "config.json")))
	for _, key := range []string{"Reg.Example.COM", "https://Reg.Example.COM", "http://Reg.Example.COM"} {
		if got, ok := cfg.CredHelpers[key]; !ok || got != "" {
			t.Errorf("credHelpers[%q] = %q (present %v), want the file-store pin", key, got, ok)
		}
	}
}
