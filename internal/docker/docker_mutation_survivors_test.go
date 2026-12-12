// SPDX-License-Identifier: MIT

package docker

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// ---- client.go: GetContainerLogs error path ----

// A non-follow read that gets no answer fails with the idle-bound message. A
// follow read has no idle bound, so a failed request must fail plainly and not
// touch the (absent) idle timer.
func TestGetContainerLogsRequestFailureMessage(t *testing.T) {
	t.Parallel()

	t.Run("non-follow names the idle bound", func(t *testing.T) {
		t.Parallel()
		c, _ := newStallLogDaemon(t, 1, func(_ http.ResponseWriter, r *http.Request) {
			<-r.Context().Done()
		})
		c.dialTimeout = 60 * time.Millisecond
		_, err := c.GetContainerLogs(t.Context(), "stall", "", "", "", false, false)
		if err == nil || !strings.Contains(err.Error(), "no response from docker") {
			t.Fatalf("error = %v, want it to say there was no response from docker", err)
		}
	})

	t.Run("follow fails without an idle timer", func(t *testing.T) {
		t.Parallel()
		c, _ := newStallLogDaemon(t, 1, func(http.ResponseWriter, *http.Request) {})
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		_, err := c.GetContainerLogs(ctx, "gone", "", "", "", true, false)
		if err == nil || !errors.Is(err, context.Canceled) {
			t.Fatalf("error = %v, want a canceled-context failure", err)
		}
		if strings.Contains(err.Error(), "no response from docker") {
			t.Fatalf("error = %v, a follow read has no idle bound to report", err)
		}
	})
}

// ---- idle_body.go: a read of zero bytes must not rearm the timer ----

type zeroReadBody struct{}

func (zeroReadBody) Read([]byte) (int, error) { return 0, nil }
func (zeroReadBody) Close() error             { return nil }

func TestIdleBodyZeroByteReadDoesNotRearmTimer(t *testing.T) {
	t.Parallel()

	var fired atomic.Bool
	b := &idleTimeoutBody{body: zeroReadBody{}, timeout: time.Hour, cancel: func() {}}
	// Stand in for the armed timer with one that is about to fire. A Read that
	// wrongly rearms it pushes the expiry out to b.timeout (an hour).
	b.timer = time.AfterFunc(40*time.Millisecond, func() { fired.Store(true) })
	defer b.timer.Stop()

	if n, err := b.Read(make([]byte, 8)); n != 0 || err != nil {
		t.Fatalf("Read = (%d, %v), want (0, nil)", n, err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for !fired.Load() && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if !fired.Load() {
		t.Fatal("timer never fired: a zero-byte read rearmed the idle timeout")
	}
}

// ---- deadline.go ----

func TestRequestDeadlineStopRestartBoundaries(t *testing.T) {
	t.Parallel()
	def := 30 * time.Second
	maxT := MaxRequestTimeout
	cases := []struct {
		name string
		path string
		want time.Duration
	}{
		{"t=0 keeps the default", "/containers/a/stop?t=0", def},
		{"t=-1 waits forever on the daemon, so the cap", "/containers/a/stop?t=-1", maxT},
		{"t=20 adds the margin", "/containers/a/stop?t=20", 20*time.Second + stopTimeoutMargin},
		{"t just under the cap is clamped to it", "/containers/a/restart?t=899", maxT},
		{"t at the cap", "/containers/a/restart?t=900", maxT},
		{"t past the cap", "/containers/a/restart?t=901", maxT},
		{"t far past the cap cannot overflow", "/containers/a/stop?t=9223372036854775807", maxT},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, explicit := RequestDeadline(http.MethodPost, tc.path, 0, false, def)
			if got != tc.want || !explicit {
				t.Fatalf("RequestDeadline(%q) = %v, %v; want %v, true", tc.path, got, explicit, tc.want)
			}
		})
	}
}

func TestRequestDeadlineHintClamps(t *testing.T) {
	t.Parallel()
	maxMs := int64(MaxRequestTimeout / time.Millisecond)
	cases := []struct {
		name string
		hint int64
		want time.Duration
	}{
		{"below the floor", 1, MinRequestTimeout},
		{"in range", 60000, time.Minute},
		{"one under the cap", maxMs - 1, MaxRequestTimeout - time.Millisecond},
		{"at the cap", maxMs, MaxRequestTimeout},
		{"one over the cap", maxMs + 1, MaxRequestTimeout},
		{"huge cannot overflow", 1 << 62, MaxRequestTimeout},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, explicit := RequestDeadline(http.MethodGet, "/info", tc.hint, true, 30*time.Second)
			if got != tc.want || !explicit {
				t.Fatalf("RequestDeadline(hint=%d) = %v, %v; want %v, true", tc.hint, got, explicit, tc.want)
			}
		})
	}
}

// ---- health_probe.go ----

// The ping runs under Timeout, defaulting to two seconds only when Timeout is
// unset. A positive Timeout is used as given.
func TestHealthProbeTimeoutDefaulting(t *testing.T) {
	t.Parallel()
	remaining := func(p *HealthProbe) time.Duration {
		t.Helper()
		var left time.Duration
		err := p.Check(t.Context(), func(ctx context.Context) error {
			deadline, ok := ctx.Deadline()
			if !ok {
				t.Error("ping context has no deadline")
			}
			left = time.Until(deadline)
			return nil
		})
		if err != nil {
			t.Fatalf("Check: %v", err)
		}
		return left
	}

	if got := remaining(&HealthProbe{}); got < time.Second || got > 2*time.Second {
		t.Fatalf("unset Timeout: ping deadline in %v, want about 2s", got)
	}
	if got := remaining(&HealthProbe{Timeout: 7 * time.Second}); got < 5*time.Second || got > 7*time.Second {
		t.Fatalf("Timeout=7s: ping deadline in %v, want about 7s", got)
	}
	if got := remaining(&HealthProbe{Timeout: -time.Second}); got < time.Second || got > 2*time.Second {
		t.Fatalf("negative Timeout: ping deadline in %v, want the 2s default", got)
	}
}

// ---- compose_registry_config.go ----

func TestWithDockerConfigOnEmptyEnv(t *testing.T) {
	t.Parallel()
	got := withDockerConfig(nil, "/tmp/cfg")
	if len(got) != 1 || got[0] != "DOCKER_CONFIG=/tmp/cfg" {
		t.Fatalf("withDockerConfig(nil) = %v, want just DOCKER_CONFIG", got)
	}
	got = withDockerConfig([]string{"A=1", "DOCKER_CONFIG=/old", "B=2"}, "/new")
	want := []string{"A=1", "B=2", "DOCKER_CONFIG=/new"}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("withDockerConfig = %v, want %v", got, want)
	}
}

func TestNewRegistryConfigDirReadsOperatorConfig(t *testing.T) {
	t.Parallel()

	read := func(t *testing.T, operatorDir string) (string, error) {
		t.Helper()
		dir, cleanup, err := newRegistryConfigDir(t.TempDir(), operatorDir, "registry.example.com")
		if err != nil {
			return "", err
		}
		defer cleanup()
		data, readErr := os.ReadFile(filepath.Join(dir, "config.json"))
		if readErr != nil {
			t.Fatalf("read generated config: %v", readErr)
		}
		return string(data), nil
	}

	t.Run("operator config is carried over", func(t *testing.T) {
		t.Parallel()
		op := t.TempDir()
		if err := os.WriteFile(filepath.Join(op, "config.json"), []byte(`{"auths":{"other.example":{"auth":"eDp5"}},"currentContext":"keepme"}`), 0o600); err != nil {
			t.Fatal(err)
		}
		got, err := read(t, op)
		if err != nil {
			t.Fatalf("newRegistryConfigDir: %v", err)
		}
		if !strings.Contains(got, "other.example") || !strings.Contains(got, "keepme") {
			t.Fatalf("generated config dropped the operator's entries: %s", got)
		}
	})

	t.Run("missing operator config is fine", func(t *testing.T) {
		t.Parallel()
		if _, err := read(t, t.TempDir()); err != nil {
			t.Fatalf("newRegistryConfigDir with no config.json: %v", err)
		}
	})

	t.Run("malformed operator config is an error", func(t *testing.T) {
		t.Parallel()
		op := t.TempDir()
		if err := os.WriteFile(filepath.Join(op, "config.json"), []byte(`[1,2`), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := read(t, op); err == nil || !strings.Contains(err.Error(), "parsing docker config") {
			t.Fatalf("error = %v, want a parsing docker config error", err)
		}
	})

	t.Run("unreadable operator config is an error", func(t *testing.T) {
		t.Parallel()
		op := t.TempDir()
		if err := os.Mkdir(filepath.Join(op, "config.json"), 0o750); err != nil {
			t.Fatal(err)
		}
		if _, err := read(t, op); err == nil || !strings.Contains(err.Error(), "reading docker config") {
			t.Fatalf("error = %v, want a reading docker config error", err)
		}
	})
}

// ---- compose.go ----

func openTestRoot(t *testing.T, dir string) *os.Root {
	t.Helper()
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = root.Close() })
	return root
}

func TestCheckRootedTargetBranches(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	mustWrite := func(rel, content string) {
		t.Helper()
		full := filepath.Join(dir, rel)
		if err := os.MkdirAll(filepath.Dir(full), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	mustWrite("ok/compose.yaml", "services: {}\n")
	mustWrite("plainfile", "x")
	mustWrite("real/target.yaml", "x")
	if err := os.MkdirAll(filepath.Join(dir, "adir"), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(dir, "real"), filepath.Join(dir, "linkdir")); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	if err := os.Symlink(filepath.Join(dir, "real", "target.yaml"), filepath.Join(dir, "linkfile")); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	root := openTestRoot(t, dir)

	cases := []struct {
		name    string
		target  string
		wantErr string
	}{
		{"regular file is fine", "ok/compose.yaml", ""},
		{"nothing there yet is fine", "new/dir/compose.yaml", ""},
		{"symlink as the target file", "linkfile", "refusing symlink file"},
		{"symlink as a directory component", "linkdir/target.yaml", "refusing symlink directory"},
		{"directory as the target file", "adir", "refusing non-regular file"},
		{"file used as a directory component", "plainfile/inner.yaml", "is not a directory"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := checkRootedTarget(root, tc.target)
			switch {
			case tc.wantErr == "" && err != nil:
				t.Fatalf("checkRootedTarget(%q) = %v, want nil", tc.target, err)
			case tc.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tc.wantErr)):
				t.Fatalf("checkRootedTarget(%q) = %v, want %q", tc.target, err, tc.wantErr)
			}
		})
	}
}

func TestMkdirRootedNoSymlinksCreatesMissingDirectories(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	root := openTestRoot(t, dir)
	if err := mkdirRootedNoSymlinks(root, "a/b/c"); err != nil {
		t.Fatalf("mkdirRootedNoSymlinks: %v", err)
	}
	if info, err := os.Stat(filepath.Join(dir, "a", "b", "c")); err != nil || !info.IsDir() {
		t.Fatalf("a/b/c was not created as a directory: %v", err)
	}
}

func TestStatRootedEnvFileReportsOnlyRegularFiles(t *testing.T) {
	t.Parallel()

	t.Run("regular file is reported", func(t *testing.T) {
		t.Parallel()
		stacks := t.TempDir()
		if err := os.MkdirAll(filepath.Join(stacks, "app"), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(stacks, "app", ".env.drydock"), []byte("A=1\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		cm := &ComposeManager{stacksDir: stacks}
		got, err := cm.statRootedEnvFile("app")
		if err != nil {
			t.Fatalf("statRootedEnvFile: %v", err)
		}
		want, _ := filepath.Abs(filepath.Join(stacks, "app", ".env.drydock"))
		if got != want {
			t.Fatalf("statRootedEnvFile = %q, want %q", got, want)
		}
	})

	t.Run("absent file is no file", func(t *testing.T) {
		t.Parallel()
		stacks := t.TempDir()
		if err := os.MkdirAll(filepath.Join(stacks, "app"), 0o750); err != nil {
			t.Fatal(err)
		}
		cm := &ComposeManager{stacksDir: stacks}
		if got, err := cm.statRootedEnvFile("app"); err != nil || got != "" {
			t.Fatalf("statRootedEnvFile = (%q, %v), want (\"\", nil)", got, err)
		}
	})

	t.Run("directory is no file", func(t *testing.T) {
		t.Parallel()
		stacks := t.TempDir()
		if err := os.MkdirAll(filepath.Join(stacks, "app", ".env.drydock"), 0o750); err != nil {
			t.Fatal(err)
		}
		cm := &ComposeManager{stacksDir: stacks}
		if got, err := cm.statRootedEnvFile("app"); err != nil || got != "" {
			t.Fatalf("statRootedEnvFile = (%q, %v), want (\"\", nil)", got, err)
		}
	})
}

// A bounded writer takes exactly what the limiter grants, reports the full
// length either way, and writes nothing once the budget is gone.
func TestBoundedWriterHonoursSharedBudget(t *testing.T) {
	t.Parallel()
	limiter := newOutputLimiter(5)
	a := &boundedWriter{limiter: limiter}
	b := &boundedWriter{limiter: limiter}

	if n, err := a.Write([]byte("abc")); n != 3 || err != nil {
		t.Fatalf("a.Write = (%d, %v), want (3, nil)", n, err)
	}
	if n, err := b.Write([]byte("defgh")); n != 5 || err != nil {
		t.Fatalf("b.Write = (%d, %v), want the full length reported", n, err)
	}
	if n, err := a.Write([]byte("zzz")); n != 3 || err != nil {
		t.Fatalf("a.Write after exhaustion = (%d, %v), want (3, nil)", n, err)
	}
	if !bytes.Equal(a.buf.Bytes(), []byte("abc")) || !bytes.Equal(b.buf.Bytes(), []byte("de")) {
		t.Fatalf("buffers = %q, %q; want abc and de", a.buf.Bytes(), b.buf.Bytes())
	}
	if !limiter.isTruncated() {
		t.Fatal("limiter did not record truncation")
	}
}

func TestComposeLogsTailBounds(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		in, want int
	}{
		{0, defaultComposeLogsTail},
		{-5, defaultComposeLogsTail},
		{1, 1},
		{maxComposeLogsTail - 1, maxComposeLogsTail - 1},
		{maxComposeLogsTail, maxComposeLogsTail},
		{maxComposeLogsTail + 1, maxComposeLogsTail},
	} {
		if got := composeLogsTail(tc.in); got != tc.want {
			t.Errorf("composeLogsTail(%d) = %d, want %d", tc.in, got, tc.want)
		}
	}
}

// ---- compose_project.go ----

// The readable prefix is capped at projectNamePrefixMax characters and any
// dash the cut leaves at its end is trimmed.
func TestDeriveProjectNamePrefixCap(t *testing.T) {
	t.Parallel()
	exact := strings.Repeat("a", projectNamePrefixMax)
	if got := deriveProjectName(exact); !strings.HasPrefix(got, exact+"-") || len(got) != projectNamePrefixMax+1+projectNameHashLen {
		t.Fatalf("deriveProjectName(40 chars) = %q, want the whole prefix kept", got)
	}
	over := strings.Repeat("a", projectNamePrefixMax+5)
	if got := deriveProjectName(over); !strings.HasPrefix(got, exact+"-") || len(got) != projectNamePrefixMax+1+projectNameHashLen {
		t.Fatalf("deriveProjectName(45 chars) = %q, want the prefix cut to 40", got)
	}
	// The 40th character is a dash after normalizing: the cut must not leave it.
	dashed := strings.Repeat("a", projectNamePrefixMax-1) + "/b"
	got := deriveProjectName(dashed)
	prefix := got[:len(got)-projectNameHashLen-1]
	if strings.HasSuffix(prefix, "-") {
		t.Fatalf("deriveProjectName(%q) = %q, prefix ends in a dash", dashed, got)
	}
}
