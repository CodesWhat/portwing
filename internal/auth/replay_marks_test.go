// SPDX-License-Identifier: MIT

package auth

import (
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// None of these tests are parallel: pinVerifyClock swaps the package clock, and
// several swap createRotationStateFile.

const marksWindow = 60

// marksBase is the pinned "now" of most tests, a whole second well clear of any
// real clock reading.
var marksBase = time.Unix(1800000000, 0)

func keyIDOf(pub ed25519.PublicKey) string {
	sum := sha256.Sum256(pub)
	return hex.EncodeToString(sum[:8])
}

// marksCache returns a cache started at start whose replay marks live in dir.
func marksCache(t *testing.T, dir string, start time.Time) *NonceLRU {
	t.Helper()
	c := NewNonceLRUStartedAt(100, marksWindow, start)
	t.Cleanup(c.Close)
	if err := c.EnableReplayMarks(dir); err != nil {
		t.Fatalf("EnableReplayMarks: %v", err)
	}
	return c
}

// plainCache is a cache with the same start and no marks, the control.
func plainCache(t *testing.T, start time.Time) *NonceLRU {
	t.Helper()
	c := NewNonceLRUStartedAt(100, marksWindow, start)
	t.Cleanup(c.Close)
	return c
}

// signedFor builds a signed GET for the given signature version.
func signedFor(t *testing.T, version string, priv ed25519.PrivateKey, pub ed25519.PublicKey, ts int64, nonce string) *http.Request {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, "/api/portwing/health", nil)
	switch version {
	case "legacy":
		signRequest(t, req, nil, priv, pub, ts, nonce)
		req.Header.Del(HeaderSignatureVersion)
	case "v2":
		signRequest(t, req, nil, priv, pub, ts, nonce)
	case "v3":
		signRequestV3(t, req, nil, priv, pub, testAgentID, ts, nonce)
	default:
		t.Fatalf("unknown version %q", version)
	}
	return req
}

func verifyMarks(reg *KeyRegistry, c *NonceLRU, req *http.Request) error {
	_, err := VerifyRequestDetailed(req, nil, reg, c, marksWindow)
	return err
}

func readMarksFile(t *testing.T, dir string) replayMarksFile {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(dir, ReplayMarksFileName))
	if err != nil {
		t.Fatalf("reading marks file: %v", err)
	}
	var f replayMarksFile
	if err := json.Unmarshal(data, &f); err != nil {
		t.Fatalf("decoding marks file %q: %v", data, err)
	}
	return f
}

func writeMarksFile(t *testing.T, dir string, f replayMarksFile) {
	t.Helper()
	data, err := json.Marshal(f)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, ReplayMarksFileName), data, 0o600); err != nil {
		t.Fatal(err)
	}
}

func wantSkew(t *testing.T, err error) {
	t.Helper()
	if !errors.Is(err, ErrTimestampSkew) {
		t.Fatalf("err = %v, want ErrTimestampSkew", err)
	}
	if got := ReasonFor(err); got != "timestamp-skew" {
		t.Fatalf("reason = %q, want timestamp-skew", got)
	}
}

// 1. A forward-dated request one process accepted is refused by the next, even
// after a crash (no flush), for every signature version. The control shows the
// startup floor alone accepts it.
func TestReplayMarks_ForwardDatedReplayRefusedAfterCrash(t *testing.T) {
	for _, version := range []string{"legacy", "v2", "v3"} {
		t.Run(version, func(t *testing.T) {
			dir := t.TempDir()
			reg, _, pub, priv := v3Setup(t, SignaturePolicy{})
			now := marksBase
			ts := now.Unix() + 30

			a := marksCache(t, dir, now.Add(-2*marksWindow*time.Second))
			pinVerifyClock(t, now)
			req := signedFor(t, version, priv, pub, ts, randomNonce(t))
			if err := verifyMarks(reg, a, req); err != nil {
				t.Fatalf("cache A refused the original: %v", err)
			}
			// A is never flushed: a crash.

			restart := now.Add(3 * time.Second)
			pinVerifyClock(t, restart)

			control := plainCache(t, restart)
			if err := verifyMarks(reg, control, req); err != nil {
				t.Fatalf("control: the floor alone should accept the forward-dated replay: %v", err)
			}

			b := marksCache(t, dir, restart)
			wantSkew(t, verifyMarks(reg, b, req))
		})
	}
}

// 2. Present-dated requests are covered by the shutdown flush, and only by it.
func TestReplayMarks_FlushCoversPresentDatedRequests(t *testing.T) {
	reg, _, pub, priv := v3Setup(t, SignaturePolicy{})
	now := marksBase

	run := func(t *testing.T, flush bool) error {
		dir := t.TempDir()
		a := marksCache(t, dir, now.Add(-2*marksWindow*time.Second))
		pinVerifyClock(t, now)
		req := signedFor(t, "v2", priv, pub, now.Unix(), randomNonce(t))
		if err := verifyMarks(reg, a, req); err != nil {
			t.Fatalf("cache A: %v", err)
		}
		if flush {
			if err := a.FlushReplayMarks(); err != nil {
				t.Fatalf("flush: %v", err)
			}
		} else if _, err := os.Stat(filepath.Join(dir, ReplayMarksFileName)); err == nil {
			t.Fatal("a present-dated accept must not write the file on its own")
		}
		// B starts in the next second, inside the floor's one second grace.
		restart := now.Add(time.Second)
		pinVerifyClock(t, restart)
		b := marksCache(t, dir, restart)
		return verifyMarks(reg, b, req)
	}

	t.Run("with flush", func(t *testing.T) { wantSkew(t, run(t, true)) })
	t.Run("without flush", func(t *testing.T) {
		if err := run(t, false); err != nil {
			t.Fatalf("without a flush the floor accepts it: %v", err)
		}
	})
}

// 3. Nothing is refused because of time since start.
func TestReplayMarks_NoRefusalWindowAfterRestart(t *testing.T) {
	reg1, _, pub1, priv1 := testSetup(t)
	reg2, _, pub2, priv2 := testSetup(t)
	dir := t.TempDir()
	now := marksBase
	pinVerifyClock(t, now)

	a := marksCache(t, dir, now.Add(-2*marksWindow*time.Second))
	mark := now.Unix() + 10
	if err := verifyMarks(reg1, a, signedFor(t, "v2", priv1, pub1, mark, randomNonce(t))); err != nil {
		t.Fatalf("A: %v", err)
	}

	// B is created at the same instant A accepted.
	b := marksCache(t, dir, now)
	// The synchronous write persisted the mark padded by replayMarksSyncLead.
	padded := mark + replayMarksSyncLead
	if got := b.marks.prior[keyIDOf(pub1)]; got != padded {
		t.Fatalf("loaded mark = %d, want %d", got, padded)
	}
	if err := verifyMarks(reg1, b, signedFor(t, "v2", priv1, pub1, padded+1, randomNonce(t))); err != nil {
		t.Fatalf("same key, padded+1: %v", err)
	}
	if err := verifyMarks(reg2, b, signedFor(t, "v2", priv2, pub2, now.Unix(), randomNonce(t))); err != nil {
		t.Fatalf("different key, now: %v", err)
	}
	// The boundary: a timestamp equal to the mark is refused.
	wantSkew(t, verifyMarks(reg1, b, signedFor(t, "v2", priv1, pub1, padded, randomNonce(t))))
	wantSkew(t, verifyMarks(reg1, b, signedFor(t, "v2", priv1, pub1, mark, randomNonce(t))))
	wantSkew(t, verifyMarks(reg1, b, signedFor(t, "v2", priv1, pub1, mark-1, randomNonce(t))))

	// A cache over a directory no process has used accepts a request signed in
	// its start second.
	fresh := marksCache(t, t.TempDir(), now)
	if err := verifyMarks(reg1, fresh, signedFor(t, "v2", priv1, pub1, now.Unix(), randomNonce(t))); err != nil {
		t.Fatalf("fresh directory, start second: %v", err)
	}
}

// 4. An absent or unwritable directory degrades to the floor.
func TestReplayMarks_AbsentDirDegrades(t *testing.T) {
	reg, _, pub, priv := testSetup(t)
	now := marksBase
	pinVerifyClock(t, now)

	missing := filepath.Join(t.TempDir(), "absent")
	c := NewNonceLRUStartedAt(100, marksWindow, now.Add(-time.Minute))
	t.Cleanup(c.Close)
	if err := c.EnableReplayMarks(missing); err == nil {
		t.Fatal("EnableReplayMarks on a missing dir should return an error")
	}
	if c.marks != nil {
		t.Fatal("nothing should be installed for a missing dir")
	}
	if err := verifyMarks(reg, c, signedFor(t, "v2", priv, pub, now.Unix()+30, randomNonce(t))); err != nil {
		t.Fatalf("verification should behave as before: %v", err)
	}
	if err := c.FlushReplayMarks(); err != nil {
		t.Fatalf("flush with marks off: %v", err)
	}
	if _, err := os.Stat(missing); !os.IsNotExist(err) {
		t.Fatalf("the directory must not be created, stat err = %v", err)
	}

	if err := c.EnableReplayMarks(""); err == nil {
		t.Fatal("an empty dir should return an error")
	}
	file := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := c.EnableReplayMarks(file); err == nil || c.marks != nil {
		t.Fatalf("a non-directory should return an error and install nothing, err = %v", err)
	}
}

func TestReplayMarks_ReadOnlyDirStillEnforcesPrior(t *testing.T) {
	reg, _, pub, priv := testSetup(t)
	now := marksBase
	pinVerifyClock(t, now)
	dir := t.TempDir()
	prior := now.Unix() + 20
	writeMarksFile(t, dir, replayMarksFile{Version: 1, Window: marksWindow, Marks: map[string]int64{keyIDOf(pub): prior}})
	// #nosec G302 -- read-only private test fixture.
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		// #nosec G302 -- restore owner write permission for cleanup.
		_ = os.Chmod(dir, 0o700)
	})
	if f, err := os.CreateTemp(dir, "probe"); err == nil {
		_ = f.Close()
		t.Skip("directory permissions are not enforced here (running as root?)")
	}

	c := NewNonceLRUStartedAt(100, marksWindow, now)
	t.Cleanup(c.Close)
	if err := c.EnableReplayMarks(dir); err == nil {
		t.Fatal("a read-only dir should return an error")
	}
	if c.marks == nil || !c.marks.readOnly {
		t.Fatal("marks should be installed read-only")
	}
	wantSkew(t, verifyMarks(reg, c, signedFor(t, "v2", priv, pub, prior, randomNonce(t))))
	if err := verifyMarks(reg, c, signedFor(t, "v2", priv, pub, prior+5, randomNonce(t))); err != nil {
		t.Fatalf("a newer forward-dated request must be accepted without writing: %v", err)
	}
	if err := c.FlushReplayMarks(); err != nil {
		t.Fatalf("flush on read-only marks: %v", err)
	}
	if got := readMarksFile(t, dir).Marks[keyIDOf(pub)]; got != prior {
		t.Fatalf("file mark = %d, want it untouched at %d", got, prior)
	}
}

// 5. A bad file is ignored and the next sync write replaces it.
func TestReplayMarks_BadFileIgnored(t *testing.T) {
	now := marksBase
	cases := map[string]func(t *testing.T, dir string){
		"corrupt json": func(t *testing.T, dir string) {
			if err := os.WriteFile(filepath.Join(dir, ReplayMarksFileName), []byte("{not json"), 0o600); err != nil {
				t.Fatal(err)
			}
		},
		"wrong version": func(t *testing.T, dir string) {
			writeMarksFile(t, dir, replayMarksFile{Version: 2, Window: marksWindow, Marks: map[string]int64{"aaaaaaaaaaaaaaaa": now.Unix() + 5}})
		},
		"zero window": func(t *testing.T, dir string) {
			writeMarksFile(t, dir, replayMarksFile{Version: 1, Window: 0, Marks: map[string]int64{"aaaaaaaaaaaaaaaa": now.Unix() + 5}})
		},
		"invalid key id": func(t *testing.T, dir string) {
			writeMarksFile(t, dir, replayMarksFile{Version: 1, Window: marksWindow, Marks: map[string]int64{"AAAA": now.Unix() + 5}})
		},
		"non-positive value": func(t *testing.T, dir string) {
			writeMarksFile(t, dir, replayMarksFile{Version: 1, Window: marksWindow, Marks: map[string]int64{"aaaaaaaaaaaaaaaa": 0}})
		},
		"oversized": func(t *testing.T, dir string) {
			pad := strings.Repeat(" ", maxReplayMarksBytes)
			data := `{"version":1,"window":60,"marks":{"aaaaaaaaaaaaaaaa":1800000005}}` + pad
			if err := os.WriteFile(filepath.Join(dir, ReplayMarksFileName), []byte(data), 0o600); err != nil {
				t.Fatal(err)
			}
		},
		"symlink": func(t *testing.T, dir string) {
			target := filepath.Join(t.TempDir(), "real.json")
			data := fmt.Sprintf(`{"version":1,"window":60,"marks":{"aaaaaaaaaaaaaaaa":%d}}`, now.Unix()+5)
			if err := os.WriteFile(target, []byte(data), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(target, filepath.Join(dir, ReplayMarksFileName)); err != nil {
				t.Skipf("symlinks unavailable: %v", err)
			}
		},
	}
	for name, setup := range cases {
		t.Run(name, func(t *testing.T) {
			reg, _, pub, priv := testSetup(t)
			pinVerifyClock(t, now)
			dir := t.TempDir()
			setup(t, dir)

			c := NewNonceLRUStartedAt(100, marksWindow, now.Add(-time.Minute))
			t.Cleanup(c.Close)
			if err := c.EnableReplayMarks(dir); err != nil {
				t.Fatalf("a bad file must not fail enable: %v", err)
			}
			if len(c.marks.prior) != 0 {
				t.Fatalf("prior = %v, want empty", c.marks.prior)
			}
			ts := now.Unix() + 30
			if err := verifyMarks(reg, c, signedFor(t, "v2", priv, pub, ts, randomNonce(t))); err != nil {
				t.Fatalf("verify: %v", err)
			}
			info, err := os.Lstat(filepath.Join(dir, ReplayMarksFileName))
			if err != nil || !info.Mode().IsRegular() {
				t.Fatalf("the file should have been replaced by a regular file, got %v, %v", info, err)
			}
			if got := readMarksFile(t, dir).Marks[keyIDOf(pub)]; got != ts+replayMarksSyncLead {
				t.Fatalf("written mark = %d, want %d", got, ts+replayMarksSyncLead)
			}
		})
	}
}

// blockingCreate swaps createRotationStateFile for one that runs hook before
// every temporary file is created, and restores it at the end of the test.
func blockingCreate(t *testing.T, hook func() error) {
	t.Helper()
	orig := createRotationStateFile
	t.Cleanup(func() { createRotationStateFile = orig })
	createRotationStateFile = func(dir, pattern string) (rotationStateFile, error) {
		if err := hook(); err != nil {
			return nil, err
		}
		return orig(dir, pattern)
	}
}

// 6. A forward-dated request is not accepted until its mark is durable, and
// concurrent ones coalesce.
func TestReplayMarks_DurableBeforeAccept(t *testing.T) {
	reg, _, pub, priv := testSetup(t)
	now := marksBase
	pinVerifyClock(t, now)
	dir := t.TempDir()
	c := marksCache(t, dir, now.Add(-time.Minute))

	entered := make(chan struct{}, 8)
	release := make(chan struct{})
	blockingCreate(t, func() error {
		entered <- struct{}{}
		<-release
		return nil
	})

	ts := now.Unix() + 30
	done := make(chan error, 1)
	go func() { done <- verifyMarks(reg, c, signedFor(t, "v2", priv, pub, ts, randomNonce(t))) }()

	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("the write never started")
	}
	select {
	case err := <-done:
		t.Fatalf("VerifyRequestDetailed returned (%v) before the mark was durable", err)
	case <-time.After(100 * time.Millisecond):
	}
	close(release)
	if err := <-done; err != nil {
		t.Fatalf("verify: %v", err)
	}
	f := readMarksFile(t, dir)
	if f.Marks[keyIDOf(pub)] != ts+replayMarksSyncLead || f.Version != 1 || f.Window != marksWindow {
		t.Fatalf("file = %+v", f)
	}
	info, err := os.Stat(filepath.Join(dir, ReplayMarksFileName))
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("file mode = %v, %v; want 0600", info, err)
	}
}

func TestReplayMarks_ConcurrentForwardDatedRequestsCoalesce(t *testing.T) {
	reg, _, pub, priv := testSetup(t)
	now := marksBase
	pinVerifyClock(t, now)
	dir := t.TempDir()
	c := marksCache(t, dir, now.Add(-time.Minute))

	var writes atomic.Int32
	blockingCreate(t, func() error {
		if writes.Add(1) == 1 {
			time.Sleep(100 * time.Millisecond) // let the others pile up
		}
		return nil
	})

	const n = 24
	ts := now.Unix() + 30
	reqs := make([]*http.Request, n)
	for i := range reqs {
		reqs[i] = signedFor(t, "v2", priv, pub, ts, randomNonce(t))
	}
	var wg sync.WaitGroup
	errs := make([]error, n)
	for i := range reqs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			errs[i] = verifyMarks(reg, c, reqs[i])
		}()
	}
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Fatalf("request %d: %v", i, err)
		}
	}
	if got := writes.Load(); got < 1 || got > 3 {
		t.Fatalf("%d writes for %d requests, want them coalesced", got, n)
	}
	if got := readMarksFile(t, dir).Marks[keyIDOf(pub)]; got != ts+replayMarksSyncLead {
		t.Fatalf("file mark = %d, want %d", got, ts+replayMarksSyncLead)
	}
}

// A flush with nothing the file doesn't already hold writes nothing: not when
// no mark was recorded, and not twice for the same marks.
func TestReplayMarks_FlushWithNothingDirtyWritesNothing(t *testing.T) {
	reg, _, pub, priv := testSetup(t)
	now := marksBase
	pinVerifyClock(t, now)
	dir := t.TempDir()
	c := marksCache(t, dir, now.Add(-time.Minute))
	file := filepath.Join(dir, ReplayMarksFileName)

	if err := c.FlushReplayMarks(); err != nil {
		t.Fatalf("flush with no marks: %v", err)
	}
	if _, err := os.Stat(file); err == nil {
		t.Fatal("a flush with no marks wrote the file")
	}

	if err := verifyMarks(reg, c, signedFor(t, "v2", priv, pub, now.Unix(), randomNonce(t))); err != nil {
		t.Fatal(err)
	}
	if err := c.FlushReplayMarks(); err != nil {
		t.Fatalf("first flush: %v", err)
	}
	first, err := os.Stat(file)
	if err != nil {
		t.Fatalf("first flush wrote nothing: %v", err)
	}

	// Remove the file: a second flush that wrongly rewrote it would bring it
	// back.
	if err := os.Remove(file); err != nil {
		t.Fatal(err)
	}
	if err := c.FlushReplayMarks(); err != nil {
		t.Fatalf("second flush: %v", err)
	}
	if _, err := os.Stat(file); err == nil {
		t.Fatalf("a flush with nothing new rewrote the file (first written %v)", first.ModTime())
	}
}

// 7. A failing write accepts the request, backs off, and recovers.
func TestReplayMarks_WriteFailureAcceptsAndRecovers(t *testing.T) {
	reg, _, pub, priv := testSetup(t)
	now := marksBase
	pinVerifyClock(t, now)
	dir := t.TempDir()
	c := marksCache(t, dir, now.Add(-time.Minute))

	var calls atomic.Int32
	var fail atomic.Bool
	fail.Store(true)
	blockingCreate(t, func() error {
		calls.Add(1)
		if fail.Load() {
			return errors.New("injected disk failure")
		}
		return nil
	})

	if err := verifyMarks(reg, c, signedFor(t, "v2", priv, pub, now.Unix()+30, randomNonce(t))); err != nil {
		t.Fatalf("a write failure must not refuse the request: %v", err)
	}
	if calls.Load() != 1 {
		t.Fatalf("calls = %d, want 1", calls.Load())
	}
	if err := verifyMarks(reg, c, signedFor(t, "v2", priv, pub, now.Unix()+31, randomNonce(t))); err != nil {
		t.Fatalf("second request: %v", err)
	}
	if calls.Load() != 1 {
		t.Fatalf("calls = %d during the backoff, want 1", calls.Load())
	}

	// A flush ignores the backoff and reports the failure.
	if err := c.FlushReplayMarks(); err == nil {
		t.Fatal("flush should surface the write failure")
	}
	if calls.Load() != 2 {
		t.Fatalf("calls = %d after flush, want 2", calls.Load())
	}

	fail.Store(false)
	c.marks.mu.Lock()
	c.marks.retryAt = time.Time{}
	c.marks.mu.Unlock()
	ts := now.Unix() + 32
	if err := verifyMarks(reg, c, signedFor(t, "v2", priv, pub, ts, randomNonce(t))); err != nil {
		t.Fatalf("recovery request: %v", err)
	}
	if got := readMarksFile(t, dir).Marks[keyIDOf(pub)]; got != ts+replayMarksSyncLead {
		t.Fatalf("file mark = %d, want %d", got, ts+replayMarksSyncLead)
	}
}

// 8. The ceiling and the window.
func TestReplayMarks_CeilingAndWindow(t *testing.T) {
	start := marksBase
	reg1, _, pub1, priv1 := testSetup(t)
	reg2, _, pub2, priv2 := testSetup(t)
	pinVerifyClock(t, start.Add(5*time.Second))
	verify := func(reg *KeyRegistry, c *NonceLRU, priv ed25519.PrivateKey, pub ed25519.PublicKey, ts int64) error {
		req := signedFor(t, "v2", priv, pub, ts, randomNonce(t))
		_, err := VerifyRequestDetailed(req, nil, reg, c, 300)
		return err
	}

	t.Run("a mark inside the file's wider window is enforced", func(t *testing.T) {
		dir := t.TempDir()
		writeMarksFile(t, dir, replayMarksFile{Version: 1, Window: 300, Marks: map[string]int64{
			keyIDOf(pub1): start.Unix() + 250, // inside start+300, beyond start+60
			keyIDOf(pub2): start.Unix() + 301, // beyond every window
		}})
		c := marksCache(t, dir, start) // own window 60
		wantSkew(t, verify(reg1, c, priv1, pub1, start.Unix()+250))
		if err := verify(reg2, c, priv2, pub2, start.Unix()+10); err != nil {
			t.Fatalf("a mark past the ceiling must be ignored: %v", err)
		}
		if _, ok := c.marks.prior[keyIDOf(pub2)]; ok {
			t.Fatal("the mark past the ceiling is still loaded")
		}
		// Accepting something forward-dated writes the larger window.
		if err := verify(reg1, c, priv1, pub1, start.Unix()+260); err != nil {
			t.Fatalf("above the mark: %v", err)
		}
		if got := readMarksFile(t, dir).Window; got != 300 {
			t.Fatalf("written window = %d, want max(300, 60)", got)
		}
	})

	t.Run("the cache's own window wins when larger", func(t *testing.T) {
		dir := t.TempDir()
		writeMarksFile(t, dir, replayMarksFile{Version: 1, Window: 30, Marks: map[string]int64{keyIDOf(pub1): start.Unix() + 10}})
		c := marksCache(t, dir, start)
		if err := verify(reg1, c, priv1, pub1, start.Unix()+40); err != nil {
			t.Fatal(err)
		}
		if got := readMarksFile(t, dir).Window; got != marksWindow {
			t.Fatalf("written window = %d, want %d", got, marksWindow)
		}
	})

	t.Run("ceiling boundary", func(t *testing.T) {
		dir := t.TempDir()
		writeMarksFile(t, dir, replayMarksFile{Version: 1, Window: marksWindow, Marks: map[string]int64{
			keyIDOf(pub1): start.Unix() + marksWindow,
			keyIDOf(pub2): start.Unix() + marksWindow + 1,
		}})
		c := marksCache(t, dir, start)
		if _, ok := c.marks.prior[keyIDOf(pub1)]; !ok {
			t.Fatal("a mark at the ceiling must be kept")
		}
		if _, ok := c.marks.prior[keyIDOf(pub2)]; ok {
			t.Fatal("a mark one past the ceiling must be dropped")
		}
	})

	t.Run("no ceiling without a start", func(t *testing.T) {
		dir := t.TempDir()
		far := start.Unix() + 100000
		writeMarksFile(t, dir, replayMarksFile{Version: 1, Window: marksWindow, Marks: map[string]int64{keyIDOf(pub1): far}})
		c := marksCache(t, dir, time.Time{})
		if got := c.marks.prior[keyIDOf(pub1)]; got != far {
			t.Fatalf("mark = %d, want %d kept", got, far)
		}
	})
}

// 9. Marks carry forward across restarts, and old ones are pruned.
func TestReplayMarks_CarryForwardAndPrune(t *testing.T) {
	start := marksBase
	reg, _, pub, priv := testSetup(t)
	pinVerifyClock(t, start)
	dir := t.TempDir()
	top := start.Unix() + 20
	other := start.Unix() + 5
	writeMarksFile(t, dir, replayMarksFile{Version: 1, Window: marksWindow, Marks: map[string]int64{
		"1111111111111111": other,
		"2222222222222222": top - replayMarksPruneSpan,     // kept, exactly at the limit
		"3333333333333333": top - replayMarksPruneSpan - 1, // dropped
	}})
	c := marksCache(t, dir, start)
	if err := verifyMarks(reg, c, signedFor(t, "v2", priv, pub, top, randomNonce(t))); err != nil {
		t.Fatal(err)
	}
	got := readMarksFile(t, dir).Marks
	want := map[string]int64{
		keyIDOf(pub):       top + replayMarksSyncLead,
		"1111111111111111": other,
		"2222222222222222": top - replayMarksPruneSpan,
	}
	if len(got) != len(want) {
		t.Fatalf("marks = %v, want %v", got, want)
	}
	for k, v := range want {
		if got[k] != v {
			t.Fatalf("marks = %v, want %v", got, want)
		}
	}

	// A second restart still knows the carried marks.
	d := marksCache(t, dir, start)
	if d.marks.prior["1111111111111111"] != other {
		t.Fatalf("carried mark lost: %v", d.marks.prior)
	}
}

// A skew window past half a day keeps marks more than one day apart live, so
// pruning against another key's highest mark must not drop them.
func TestReplayMarks_WideWindowKeepsMarksPastADay(t *testing.T) {
	// The second case is the review scenario: a two-day window, key A at
	// now+30s and key B at now+100000s. B sits 99970s above A, more than a day
	// and well inside two windows, so saving B must keep A.
	for _, tc := range []struct {
		name       string
		window     int
		offA, offB int64
	}{
		{"just past a day apart", 100000, 30, 30 + replayMarksPruneSpan + 1},
		{"two day window", 2 * 86400, 30, 100000},
	} {
		t.Run(tc.name, func(t *testing.T) {
			start := marksBase
			regA, _, pubA, privA := testSetup(t)
			regB, _, pubB, privB := testSetup(t)
			pinVerifyClock(t, start)
			dir := t.TempDir()
			newCache := func() *NonceLRU {
				c := NewNonceLRUStartedAt(100, tc.window, start)
				t.Cleanup(c.Close)
				if err := c.EnableReplayMarks(dir); err != nil {
					t.Fatalf("EnableReplayMarks: %v", err)
				}
				return c
			}
			verify := func(reg *KeyRegistry, c *NonceLRU, priv ed25519.PrivateKey, pub ed25519.PublicKey, ts int64) error {
				_, err := VerifyRequestDetailed(signedFor(t, "v2", priv, pub, ts, randomNonce(t)), nil, reg, c, tc.window)
				return err
			}

			tsA := start.Unix() + tc.offA
			tsB := start.Unix() + tc.offB
			c := newCache()
			if err := verify(regA, c, privA, pubA, tsA); err != nil {
				t.Fatal(err)
			}
			if err := verify(regB, c, privB, pubB, tsB); err != nil {
				t.Fatal(err)
			}
			marks := readMarksFile(t, dir).Marks
			if marks[keyIDOf(pubA)] != tsA+replayMarksSyncLead || marks[keyIDOf(pubB)] != tsB+replayMarksSyncLead {
				t.Fatalf("marks = %v, want both kept (A=%d B=%d)", marks, tsA, tsB)
			}

			// A crash and restart: A's captured request is still inside the clock
			// window and above the start floor, so only its mark refuses it.
			wantSkew(t, verify(regA, newCache(), privA, pubA, tsA))
		})
	}
}

func TestReplayMarks_PruneSpan(t *testing.T) {
	for _, tc := range []struct {
		window int64
		want   int64
	}{
		{60, replayMarksPruneSpan},
		{43200, replayMarksPruneSpan},
		{43201, 86402},
		{100000, 200000},
		{math.MaxInt64/2 + 1, math.MaxInt64},
		{math.MaxInt64, math.MaxInt64},
	} {
		if got := (&replayMarks{window: tc.window}).pruneSpan(); got != tc.want {
			t.Errorf("pruneSpan(window=%d) = %d, want %d", tc.window, got, tc.want)
		}
	}
}

// 10. Policy rejections record nothing, and in-process lower timestamps verify.
func TestReplayMarks_PolicyRejectionRecordsNothing(t *testing.T) {
	now := marksBase
	pinVerifyClock(t, now)
	dir := t.TempDir()
	reg, _, pub, priv := v3Setup(t, SignaturePolicy{MinVersion: 3})
	c := marksCache(t, dir, now.Add(-time.Minute))

	err := verifyMarks(reg, c, signedFor(t, "v2", priv, pub, now.Unix()+30, randomNonce(t)))
	if !errors.Is(err, ErrSignatureVersionTooLow) {
		t.Fatalf("err = %v, want ErrSignatureVersionTooLow", err)
	}
	if _, ok := c.marks.cur[keyIDOf(pub)]; ok {
		t.Fatal("a policy rejection recorded a mark")
	}
	if _, err := os.Stat(filepath.Join(dir, ReplayMarksFileName)); err == nil {
		t.Fatal("a policy rejection wrote the file")
	}
}

func TestReplayMarks_InProcessLowerTimestampsStillVerify(t *testing.T) {
	now := marksBase
	pinVerifyClock(t, now)
	reg, _, pub, priv := testSetup(t)
	c := marksCache(t, t.TempDir(), now.Add(-time.Minute))
	for _, ts := range []int64{now.Unix() + 30, now.Unix() + 10, now.Unix(), now.Unix() - 20} {
		if err := verifyMarks(reg, c, signedFor(t, "v2", priv, pub, ts, randomNonce(t))); err != nil {
			t.Fatalf("ts %d: %v", ts, err)
		}
	}
}

func TestReplayMarks_NilReceiverIsSafe(t *testing.T) {
	var m *replayMarks
	if m.refuses("0123456789abcdef", 1) {
		t.Fatal("nil marks must not refuse")
	}
	m.record("0123456789abcdef", 1, 0)
	if err := m.flush(); err != nil {
		t.Fatal(err)
	}
}

// A controller whose clock runs ahead sends a new future timestamp every second.
// The padded mark covers the next replayMarksSyncLead of them, so they cost one
// write, not one each.
func TestReplayMarks_SkewedControllerBatchesWrites(t *testing.T) {
	reg, _, pub, priv := testSetup(t)
	now := marksBase
	pinVerifyClock(t, now)
	dir := t.TempDir()
	c := marksCache(t, dir, now.Add(-time.Minute))

	var writes atomic.Int32
	blockingCreate(t, func() error {
		writes.Add(1)
		return nil
	})

	for i := int64(1); i <= 5; i++ {
		if err := verifyMarks(reg, c, signedFor(t, "v2", priv, pub, now.Unix()+i, randomNonce(t))); err != nil {
			t.Fatalf("ts now+%d: %v", i, err)
		}
	}
	if got := writes.Load(); got != 1 {
		t.Fatalf("%d writes for 5 forward-dated requests, want 1", got)
	}
	want := now.Unix() + 1 + replayMarksSyncLead
	if got := readMarksFile(t, dir).Marks[keyIDOf(pub)]; got != want {
		t.Fatalf("file mark = %d, want %d", got, want)
	}

	// Past the padded mark the next timestamp writes again.
	if err := verifyMarks(reg, c, signedFor(t, "v2", priv, pub, want+1, randomNonce(t))); err != nil {
		t.Fatal(err)
	}
	if got := writes.Load(); got != 2 {
		t.Fatalf("%d writes after leaving the padded range, want 2", got)
	}
}

// After a crash the padded mark refuses what it covers and nothing above it.
func TestReplayMarks_PaddedMarkEnforcedAfterCrash(t *testing.T) {
	reg, _, pub, priv := testSetup(t)
	now := marksBase
	pinVerifyClock(t, now)
	dir := t.TempDir()
	a := marksCache(t, dir, now.Add(-time.Minute))
	ts := now.Unix() + 5
	if err := verifyMarks(reg, a, signedFor(t, "v2", priv, pub, ts, randomNonce(t))); err != nil {
		t.Fatal(err)
	}
	// A is never flushed: a crash.
	padded := ts + replayMarksSyncLead
	b := marksCache(t, dir, now)
	wantSkew(t, verifyMarks(reg, b, signedFor(t, "v2", priv, pub, ts+1, randomNonce(t))))
	wantSkew(t, verifyMarks(reg, b, signedFor(t, "v2", priv, pub, padded, randomNonce(t))))
	if err := verifyMarks(reg, b, signedFor(t, "v2", priv, pub, padded+1, randomNonce(t))); err != nil {
		t.Fatalf("a timestamp above the padded mark: %v", err)
	}
}

// The padded mark never exceeds the agent clock plus the skew window, so the
// startup check keeps it. A timestamp at the edge of the window is not padded.
func TestReplayMarks_PaddedMarkCappedAtSkewWindow(t *testing.T) {
	reg, _, pub, priv := testSetup(t)
	now := marksBase
	pinVerifyClock(t, now)
	dir := t.TempDir()
	a := marksCache(t, dir, now.Add(-time.Minute))
	ts := now.Unix() + marksWindow - 3
	if err := verifyMarks(reg, a, signedFor(t, "v2", priv, pub, ts, randomNonce(t))); err != nil {
		t.Fatal(err)
	}
	capped := now.Unix() + marksWindow
	if got := readMarksFile(t, dir).Marks[keyIDOf(pub)]; got != capped {
		t.Fatalf("file mark = %d, want the cap %d", got, capped)
	}
	// Restarted at the same instant, the mark is within the ceiling and kept.
	b := marksCache(t, dir, now)
	if got := b.marks.prior[keyIDOf(pub)]; got != capped {
		t.Fatalf("reloaded mark = %d, want %d", got, capped)
	}
}

// A graceful shutdown has seen every request, so its flush writes the exact
// mark, not the crash-protection padding, and the next process has no refusal
// window.
func TestReplayMarks_GracefulFlushWritesExactMarks(t *testing.T) {
	reg, _, pub, priv := testSetup(t)
	now := marksBase
	pinVerifyClock(t, now)
	dir := t.TempDir()
	a := marksCache(t, dir, now.Add(-time.Minute))
	mark := now.Unix() + 5
	if err := verifyMarks(reg, a, signedFor(t, "v2", priv, pub, mark, randomNonce(t))); err != nil {
		t.Fatal(err)
	}
	if got := readMarksFile(t, dir).Marks[keyIDOf(pub)]; got != mark+replayMarksSyncLead {
		t.Fatalf("sync write = %d, want the padded %d", got, mark+replayMarksSyncLead)
	}
	if err := a.FlushReplayMarks(); err != nil {
		t.Fatal(err)
	}
	if got := readMarksFile(t, dir).Marks[keyIDOf(pub)]; got != mark {
		t.Fatalf("flushed mark = %d, want the exact %d", got, mark)
	}

	b := marksCache(t, dir, now)
	if err := verifyMarks(reg, b, signedFor(t, "v2", priv, pub, mark+1, randomNonce(t))); err != nil {
		t.Fatalf("mark+1 after a graceful restart: %v", err)
	}
	wantSkew(t, verifyMarks(reg, b, signedFor(t, "v2", priv, pub, mark, randomNonce(t))))
}

// A window read from the file can be as large as MaxInt64. The ceiling is the
// start plus that window, and a wrapped sum is negative: it would drop every
// mark and let a replay through. The ceiling saturates instead.
func TestReplayMarks_HugeWindowDoesNotWrapTheCeiling(t *testing.T) {
	start := marksBase
	id := keyIDOf(ed25519.PublicKey(make([]byte, ed25519.PublicKeySize)))
	for _, tc := range []struct {
		name   string
		window int64
		mark   int64
	}{
		{"max window, near mark", math.MaxInt64, start.Unix() + 30},
		{"max window, max mark", math.MaxInt64, math.MaxInt64},
		{"window just wraps the sum", math.MaxInt64 - start.Unix() + 1, start.Unix() + 30},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			writeMarksFile(t, dir, replayMarksFile{Version: 1, Window: tc.window, Marks: map[string]int64{id: tc.mark}})
			c := marksCache(t, dir, start)
			if got := c.marks.prior[id]; got != tc.mark {
				t.Fatalf("mark = %d, want %d kept", got, tc.mark)
			}
			if !c.marks.refuses(id, tc.mark) || !c.marks.refuses(id, 1) {
				t.Fatal("a kept mark must refuse timestamps at or below it")
			}
		})
	}
}
