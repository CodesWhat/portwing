// SPDX-License-Identifier: MIT

package docker

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// closeErrBody is a response body whose Close fails, to reach the branches
// that log a body-close failure instead of returning it.
type closeErrBody struct {
	io.Reader
	closed atomic.Bool
}

func (b *closeErrBody) Close() error {
	b.closed.Store(true)
	return errors.New("close failed")
}

type closeErrTransport struct {
	status int
	body   *closeErrBody
}

func (rt *closeErrTransport) RoundTrip(*http.Request) (*http.Response, error) {
	return &http.Response{
		StatusCode: rt.status,
		Body:       rt.body,
		Header:     make(http.Header),
		Proto:      "HTTP/1.1",
		ProtoMajor: 1,
		ProtoMinor: 1,
	}, nil
}

func newCloseErrClient(status int, payload string) (*Client, *closeErrBody) {
	body := &closeErrBody{Reader: strings.NewReader(payload)}
	rt := &closeErrTransport{status: status, body: body}
	return &Client{
		socketPath:   "/var/run/docker.sock",
		apiVersion:   "v1.44",
		httpClient:   &http.Client{Transport: rt},
		streamClient: &http.Client{Transport: rt},
	}, body
}

func TestDoRejectsPathThatIsNotAValidRequestURI1210(t *testing.T) {
	t.Parallel()

	rt := &closeErrTransport{status: http.StatusOK, body: &closeErrBody{Reader: strings.NewReader("")}}
	c := &Client{apiVersion: "v1.44", httpClient: &http.Client{Transport: rt}}

	resp, err := c.Do(t.Context(), http.MethodGet, "/containers/\x00/json", nil)
	if resp != nil {
		_ = resp.Body.Close()
	}
	if err == nil || !strings.Contains(err.Error(), "creating Docker API request") {
		t.Fatalf("Do with a control byte in the path: err = %v, want creating Docker API request", err)
	}
}

func TestGetContainerLogsNon200ReturnsAPIErrorWhenBodyCloseFails1210(t *testing.T) {
	t.Parallel()

	for _, follow := range []bool{false, true} {
		c, body := newCloseErrClient(http.StatusNotFound, `{"message":"no such container"}`)

		_, err := c.GetContainerLogs(t.Context(), "abc", LogOptions{Follow: follow})
		var apiErr *APIError
		if !errors.As(err, &apiErr) || apiErr.Status != http.StatusNotFound || apiErr.Message != "no such container" {
			t.Fatalf("follow=%v: err = %v, want APIError 404 'no such container'", follow, err)
		}
		if !body.closed.Load() {
			t.Fatalf("follow=%v: response body was not closed", follow)
		}
	}
}

func TestGetEventsNon200ReturnsAPIErrorWhenBodyCloseFails1210(t *testing.T) {
	t.Parallel()

	c, body := newCloseErrClient(http.StatusInternalServerError, `{"message":"daemon down"}`)

	_, err := c.GetEvents(t.Context())
	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.Status != http.StatusInternalServerError || apiErr.Message != "daemon down" {
		t.Fatalf("err = %v, want APIError 500 'daemon down'", err)
	}
	if !body.closed.Load() {
		t.Fatal("response body was not closed")
	}
}

// pastFirstDeadlineContext reports an already-expired deadline on its first
// Deadline call (StartExec's own read of it) and a far-future one afterwards
// (the dialer's), so the dial succeeds and the handshake deadline StartExec
// sets on the conn has already passed.
type pastFirstDeadlineContext struct {
	context.Context
	calls atomic.Int32
}

func (c *pastFirstDeadlineContext) Deadline() (time.Time, bool) {
	if c.calls.Add(1) == 1 {
		return time.Now().Add(-time.Minute), true
	}
	return time.Now().Add(time.Hour), true
}

func TestStartExecWriteFailureClosesConn1210(t *testing.T) {
	t.Parallel()

	sockPath := filepath.Join(shortTempDir(t), "d.sock")
	ln, err := net.Listen("unix", sockPath)
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	t.Cleanup(func() { _ = ln.Close() })

	c := &Client{socketPath: sockPath, apiVersion: "v1.44"}
	ctx := &pastFirstDeadlineContext{Context: t.Context()}

	_, err = c.StartExec(ctx, "exec-123", false)
	if err == nil || !strings.Contains(err.Error(), "writing exec start request") {
		t.Fatalf("err = %v, want writing exec start request", err)
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) && ctx.Err() != nil {
		t.Fatalf("write failure was attributed to the context: %v", err)
	}
}

// errAfterContext reports a live context for its first okCalls Err calls and
// context.Canceled afterwards. Its Done channel is nil, which select treats as
// never ready, so only the Err checks can observe the cancellation.
type errAfterContext struct {
	context.Context
	okCalls int32
	calls   atomic.Int32
}

func (c *errAfterContext) Err() error {
	if c.calls.Add(1) > c.okCalls {
		return context.Canceled
	}
	return nil
}

func (c *errAfterContext) Done() <-chan struct{} { return nil }

func TestExecuteReportsCancellationAfterLockAcquired1210(t *testing.T) {
	t.Parallel()

	cm := &ComposeManager{stacksDir: t.TempDir()}
	// lockStack checks Err before and after taking the slot; the third check
	// is Execute's own, once the lock is held.
	ctx := &errAfterContext{Context: context.Background(), okCalls: 2}

	resp, err := cm.Execute(ctx, ComposeRequest{StackName: "s", Operation: "up", Files: map[string]string{"docker-compose.yml": "services: {}\n"}})
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if resp.Success || resp.Error != context.Canceled.Error() {
		t.Fatalf("resp = %+v, want failure %q", resp, context.Canceled)
	}
	if got := ctx.calls.Load(); got != 3 {
		t.Fatalf("Err called %d times, want 3", got)
	}
	if _, statErr := os.Stat(filepath.Join(cm.stacksDir, "s")); !os.IsNotExist(statErr) {
		t.Fatalf("cancelled request still wrote its stack: stat err = %v", statErr)
	}
	if len(cm.stackLocks) != 0 {
		t.Fatalf("stack lock leaked: %d entries", len(cm.stackLocks))
	}
}

func TestPathWithinRejectsUnrelatablePaths1210(t *testing.T) {
	t.Parallel()

	abs := t.TempDir()
	// Rel cannot relate an absolute base to a relative target.
	if pathWithin(abs, "relative/target") {
		t.Fatal("pathWithin(absolute, relative) = true, want false")
	}
}

func TestWriteStackFilesStacksDirUnderAFileFails1210(t *testing.T) {
	t.Parallel()

	blocker := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(blocker, []byte("x"), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	cm := &ComposeManager{stacksDir: filepath.Join(blocker, "stacks")}

	err := cm.writeStackFiles(ComposeRequest{StackName: "s", Files: map[string]string{"docker-compose.yml": "x"}})
	if err == nil || !strings.Contains(err.Error(), "creating stacks directory") {
		t.Fatalf("err = %v, want creating stacks directory", err)
	}
}

// lockedDir returns a directory with no permission bits, restoring them on
// cleanup so t.TempDir can remove it. It skips where permissions don't bind.
func lockedDir(t *testing.T, path string) {
	t.Helper()
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("directory permissions are not enforced here")
	}
	if err := os.Chmod(path, 0o000); err != nil {
		t.Fatalf("Chmod: %v", err)
	}
	t.Cleanup(func() { _ = os.Chmod(path, 0o700) }) //nolint:gosec // test-owned dir
}

func TestWriteStackFilesUnopenableStacksDirFails1210(t *testing.T) {
	t.Parallel()

	stacks := t.TempDir()
	cm := &ComposeManager{stacksDir: stacks}
	lockedDir(t, stacks)

	err := cm.writeStackFiles(ComposeRequest{StackName: "s", Files: map[string]string{"docker-compose.yml": "x"}})
	if err == nil || !strings.Contains(err.Error(), "opening stacks directory") {
		t.Fatalf("err = %v, want opening stacks directory", err)
	}
}

func TestMkdirRootedNoSymlinksReportsUnreadableComponent1210(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "a"), 0o700); err != nil {
		t.Fatalf("Mkdir: %v", err)
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatalf("OpenRoot: %v", err)
	}
	t.Cleanup(func() { _ = root.Close() })
	lockedDir(t, filepath.Join(dir, "a"))

	err = mkdirRootedNoSymlinks(root, "a/b")
	if err == nil || !strings.Contains(err.Error(), "checking directory") {
		t.Fatalf("err = %v, want checking directory", err)
	}
}

// removeWorkingDir moves the process into a directory and deletes it, so a
// relative path can no longer be made absolute. It skips where the OS still
// resolves the working directory. Tests using it can't run in parallel.
func removeWorkingDir(t *testing.T) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("a working directory can't be removed on windows")
	}
	gone := filepath.Join(t.TempDir(), "gone")
	if err := os.Mkdir(gone, 0o700); err != nil {
		t.Fatalf("Mkdir: %v", err)
	}
	t.Chdir(gone)
	if err := os.Remove(gone); err != nil {
		t.Fatalf("Remove: %v", err)
	}
	if _, err := filepath.Abs("relative"); err == nil {
		t.Skip("filepath.Abs still resolves after the working directory is removed")
	}
}

func TestRelativeStacksDirFailsWhenWorkingDirIsGone1210(t *testing.T) {
	removeWorkingDir(t)
	cm := &ComposeManager{stacksDir: "stacks"}

	if _, err := canonicalStackLockPath(cm.stacksDir); err == nil {
		t.Error("canonicalStackLockPath: err = nil, want an Abs failure")
	}

	resp, err := cm.Execute(context.Background(), ComposeRequest{StackName: "s", Operation: "up"})
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if resp.Success || resp.Error == "" {
		t.Errorf("Execute resp = %+v, want a failure", resp)
	}

	if _, err := cm.resolveStackRoot("s"); err == nil || !strings.Contains(err.Error(), "resolving stacks dir") {
		t.Errorf("resolveStackRoot: err = %v, want resolving stacks dir", err)
	}
	if _, err := cm.rootedPath("s", "docker-compose.yml"); err == nil || !strings.Contains(err.Error(), "resolving stacks directory") {
		t.Errorf("rootedPath: err = %v, want resolving stacks directory", err)
	}
}
