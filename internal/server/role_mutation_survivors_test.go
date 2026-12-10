// SPDX-License-Identifier: MIT

package server

import (
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/codeswhat/portwing/internal/metrics"
)

// An escaped key counts as a name only when it decodes to exactly that name. A
// key spelling "Config" with a unicode escape for its i does decode to it, while
// the same escape in "Confix" does not, and an invalid escape never matches.
func TestJSONKeyIsComparesTheDecodedKey(t *testing.T) {
	t.Parallel()

	const esc = "\x5cu0069" // backslash, u, 0069: the escape for the letter i
	tests := []struct {
		key  string
		name string
		want bool
	}{
		{`"Config"`, "Config", true},
		{`"Conf` + esc + `g"`, "Config", true},
		{`"Conf` + esc + `x"`, "Config", false},
		{`"Conf` + esc + `g"`, "ContainerConfig", false},
		{`"Conf\q"`, "Config", false},
		{`"` + esc[:1] + `u0043onfig"`, "Config", true}, // the escape is the first byte inside the quotes
	}
	for _, tt := range tests {
		if got := jsonKeyIs([]byte(tt.key), tt.name); got != tt.want {
			t.Errorf("jsonKeyIs(%s, %q) = %v, want %v", tt.key, tt.name, got, tt.want)
		}
	}
}

// recoveryAvailable is true only for a tracked source that is locked out inside
// its window and hasn't spent its recovery comparison.
func TestRecoveryAvailableNeedsTrackedLockedSourceInsideWindow(t *testing.T) {
	t.Parallel()

	rl := NewRateLimiter()
	t.Cleanup(rl.Stop)
	rl.maxFails = 3
	rl.window = time.Minute

	const ip = "198.51.100.7"
	if rl.recoveryAvailable(ip) {
		t.Fatal("an untracked source has a recovery comparison")
	}

	rl.mu.Lock()
	rl.attempts[limiterKey(ip)] = &ipAttempts{count: 1, firstFail: time.Now()}
	rl.mu.Unlock()
	if rl.recoveryAvailable(ip) {
		t.Fatal("a tracked source under the failure limit has a recovery comparison")
	}

	rl.mu.Lock()
	rl.attempts[limiterKey(ip)] = &ipAttempts{count: 3, firstFail: time.Now()}
	rl.mu.Unlock()
	if !rl.recoveryAvailable(ip) {
		t.Fatal("a locked-out source lost its recovery comparison")
	}

	rl.mu.Lock()
	rl.attempts[limiterKey(ip)].recoveryUsed = true
	rl.mu.Unlock()
	if rl.recoveryAvailable(ip) {
		t.Fatal("a spent recovery comparison is still available")
	}
}

// A source at the failure limit is locked out only while its window is open. A
// failure stamped long before the window began is not a lockout.
func TestInLockedWindowRequiresAnOpenWindow(t *testing.T) {
	t.Parallel()

	rl := NewRateLimiter()
	t.Cleanup(rl.Stop)
	rl.maxFails = 3
	rl.window = time.Minute

	tests := []struct {
		name string
		a    *ipAttempts
		want bool
	}{
		{"at the limit inside the window", &ipAttempts{count: 3, firstFail: time.Now()}, true},
		{"at the limit after the window", &ipAttempts{count: 3, firstFail: time.Now().Add(-time.Hour)}, false},
		{"under the limit inside the window", &ipAttempts{count: 2, firstFail: time.Now()}, false},
		{"no failure recorded", &ipAttempts{count: 3}, false},
	}
	for _, tt := range tests {
		rl.mu.Lock()
		got := rl.inLockedWindow(tt.a)
		rl.mu.Unlock()
		if got != tt.want {
			t.Errorf("%s: inLockedWindow = %v, want %v", tt.name, got, tt.want)
		}
	}
}

// The network and volume routes take a name, so the bare collection path with
// nothing after the slash is not one.
func TestReadonlyAllowedNeedsANameAfterNetworkAndVolumePrefix(t *testing.T) {
	t.Parallel()

	for _, p := range []string{"/networks/", "/volumes/"} {
		if readonlyAllowed(http.MethodGet, p) {
			t.Errorf("GET %s allowed with no name", p)
		}
		if !readonlyAllowed(http.MethodGet, p+"x") {
			t.Errorf("GET %sx refused", p)
		}
	}
}

// The scanners stop at the end of the input rather than reading past it.
func TestJSONScannersStopAtEndOfInput(t *testing.T) {
	t.Parallel()

	if got := skipJSONSpace([]byte("  "), 0); got != 2 {
		t.Errorf("skipJSONSpace of two spaces = %d, want 2", got)
	}
	if got := skipJSONSpace(nil, 0); got != 0 {
		t.Errorf("skipJSONSpace of nothing = %d, want 0", got)
	}
	if got := skipJSONValue([]byte("123"), 0); got != 3 {
		t.Errorf("skipJSONValue of a bare number = %d, want 3", got)
	}
}

// A readonly key refused by the role gate still counts as a 403 in the request
// metrics.
func TestRoleForbiddenRequestIsCountedInMetrics(t *testing.T) {
	t.Parallel()

	rig := newRoleRig(t)
	rec := rig.do(t, rig.readonly, http.MethodPost, "/containers/abc/restart", "")
	if !isRoleRefusal(rec) {
		t.Fatalf("restart by a readonly key: %d %s, want the role refusal", rec.Code, rec.Body.String())
	}
	var out strings.Builder
	rig.s.metrics.WritePrometheus(&out, metrics.EscapeLabelValue)
	if want := `portwing_http_requests_total{method="POST",code="403"} 1`; !strings.Contains(out.String(), want) {
		t.Fatalf("metrics missing %q:\n%s", want, out.String())
	}
}
