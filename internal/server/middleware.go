// SPDX-License-Identifier: MIT

package server

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"os"
	"runtime/debug"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/codeswhat/portwing/internal/audit"
	"github.com/codeswhat/portwing/internal/auth"
	applog "github.com/codeswhat/portwing/internal/log"
	"github.com/codeswhat/portwing/internal/metrics"
)

// tokenVerifier is the interface used by the authentication middleware to verify a presented
// token. It abstracts over plain-text and Argon2id verification.
type tokenVerifier interface {
	Verify(token string) bool
}

type capacityTokenVerifier interface {
	VerifyWithCapacity(token string) (valid bool, attempted bool)
}

// coldTokenVerifier is implemented by verifiers whose check can need an
// expensive derivation. wouldDerive reports whether verifying the next token
// would run one, so a locked-out source can be refused before any work starts.
type coldTokenVerifier interface {
	wouldDerive() bool
	// verifyRecovery is the cold verification a locked-out source gets once
	// per failure window. At most one runs at a time agent-wide, inside the
	// verifier's own cold-derivation cap.
	verifyRecovery(token string) (valid bool, attempted bool)
}

// cheapCredentialVerifier is implemented by a verifier that accepts a second
// credential by a constant-time digest comparison of a high-entropy secret,
// ahead of the one that may need a derivation. The middleware always compares
// it first, with no allowance, and never reserves the cold recovery for it.
type cheapCredentialVerifier interface {
	verifyCheap(token string) bool
}

func verifyTokenWithCapacity(verifier tokenVerifier, token string) (bool, bool) {
	if bounded, ok := verifier.(capacityTokenVerifier); ok {
		return bounded.VerifyWithCapacity(token)
	}
	return verifier.Verify(token), true
}

// rawTokenVerifier performs timing-safe comparison against a plain-text token.
type rawTokenVerifier struct {
	digest [sha256.Size]byte
}

func newRawTokenVerifier(token string) *rawTokenVerifier {
	return &rawTokenVerifier{digest: sha256.Sum256([]byte(token))}
}

func (v *rawTokenVerifier) Verify(token string) bool {
	presented := sha256.Sum256([]byte(token))
	return subtle.ConstantTimeCompare(presented[:], v.digest[:]) == 1
}

const (
	// Header names only; these are not secret values.
	// #nosec G101 -- header name constant; not a credential.
	headerPortwingToken = "X-Portwing-Token"
	// #nosec G101 -- header name constant; not a credential.
	headerDrydockAgentSecret     = "X-Dd-Agent-Secret"
	defaultMaxEnrollmentInFlight = 32
)

// RateLimiter tracks failed authentication attempts by IP address and blocks
// IPs that exceed the failure threshold within a rolling window.
type RateLimiter struct {
	mu       sync.Mutex
	attempts map[string]*ipAttempts
	abuse    map[string]*ipAttempts
	// stalls counts signed requests whose body read hit the pre-auth
	// deadline, apart from failed credentials: a slow controller's stalled
	// uploads say nothing about whether its credentials are good.
	stalls   map[string]*ipAttempts
	maxFails int
	window   time.Duration
	maxIPs   int
	// overflowCompares counts the bearer comparisons charged, in the window
	// that began at overflowStart, to every source the full attempts table
	// cannot track. They share one allowance of maxFails per window. Guarded
	// by mu.
	overflowCompares int
	overflowStart    time.Time
	// maxInFlight bounds concurrent credential checks from one source before
	// any expensive verifier work begins.
	maxInFlight int
	// maxEnrollmentInFlight bounds unauthenticated enrollment handlers across
	// all sources, including addresses that cannot be added to attempts.
	maxEnrollmentInFlight int
	enrollmentInFlight    int

	// preAuth bounds, per limiter key, how many requests are in the
	// pre-verification phase (header/body read plus the credential check).
	// Entries exist only while a request holds or waits for a slot.
	preAuthMu sync.Mutex
	preAuth   map[string]*preAuthSem
	// preAuthFree is a bounded free list of idle semaphores. Guarded by
	// preAuthMu.
	preAuthFree []*preAuthSem
	// overBudgetReads counts, per limiter key, the reduced-allowance body
	// reads an over-budget source has in progress. Guarded by preAuthMu.
	overBudgetReads map[string]int
	// largeBody counts, per limiter key, the large signed-body slots a
	// source holds. It is guarded by largeBodyMu, which also covers the
	// non-blocking take from largeSignedBodySlots so the count and the slot
	// move together.
	largeBodyMu sync.Mutex
	largeBody   map[string]int
	maxPreAuth  int

	// bodyBudget is the agent-wide pool of bytes unauthenticated signed
	// requests may have reserved for buffering their bodies: 0 means
	// defaultPreAuthBodyBudget, negative disables the pool. bodyReserved and
	// bodyBySource track what is held, in total and per limiter key. All three
	// are guarded by bodyBudgetMu.
	bodyBudgetMu sync.Mutex
	bodyBudget   int64
	bodyReserved int64
	bodyBySource map[string]int64

	trustedProxies []*net.IPNet

	done chan struct{}
}

// limiterKey maps a client address to the key the rate limiter tracks it by.
// IPv6 sources are keyed by their /64 prefix, because one host or customer
// typically owns a whole /64 and could otherwise rotate through addresses to
// get a fresh failure budget per request. IPv4 and IPv4-mapped IPv6 addresses
// stay per address. Anything that doesn't parse as an IP is returned as is, so
// an already-built key passes through unchanged.
func limiterKey(ip string) string {
	addr, err := netip.ParseAddr(ip)
	if err != nil {
		return ip
	}
	addr = addr.WithZone("").Unmap()
	// Build the key in a stack buffer and hand back the caller's string when it
	// is already the key, which it is for every plain IPv4 address. That keeps
	// this per-request call from allocating.
	var buf [48]byte
	var key []byte
	if addr.Is4() {
		key = addr.AppendTo(buf[:0])
	} else {
		// Prefix only errors for a bit count outside 0-128, never for 64.
		prefix, _ := addr.Prefix(64)
		key = prefix.AppendTo(buf[:0])
	}
	if string(key) == ip {
		return ip
	}
	return string(key)
}

type ipAttempts struct {
	count     int
	firstFail time.Time
	inFlight  int
	// recoveryUsed is set while the window's one cold recovery comparison is
	// reserved or spent. It resets whenever a new failure window starts.
	recoveryUsed bool
	// lockedCompares counts the bearer comparisons charged to the failure
	// window whose firstFail equals lockedWindow, once the source is at the
	// failure limit. A different firstFail means a newer window, so the count
	// is stale and starts over.
	lockedCompares int
	lockedWindow   time.Time
}

// NewRateLimiter returns a RateLimiter that allows 10 failures per IP within
// a one-minute window. A background goroutine prunes expired entries every
// five minutes.
func NewRateLimiter() *RateLimiter {
	rl := &RateLimiter{
		attempts:              make(map[string]*ipAttempts),
		abuse:                 make(map[string]*ipAttempts),
		stalls:                make(map[string]*ipAttempts),
		maxFails:              10,
		window:                time.Minute,
		maxIPs:                10000,
		maxInFlight:           2,
		maxEnrollmentInFlight: defaultMaxEnrollmentInFlight,
		done:                  make(chan struct{}),
	}
	go rl.cleanup()
	return rl
}

// Stop terminates the background cleanup goroutine. It is idempotent.
func (rl *RateLimiter) Stop() {
	select {
	case <-rl.done:
	default:
		close(rl.done)
	}
}

// cleanup runs every 5 minutes and removes entries whose window has expired.
func (rl *RateLimiter) cleanup() {
	ticker := time.NewTicker(5 * time.Minute)
	defer ticker.Stop()

	for {
		select {
		case <-rl.done:
			return
		case <-ticker.C:
			rl.sweepExpired(time.Now())
		}
	}
}

// sweepExpired drops entries whose window closed before now. It is split out of
// cleanup so the pruning rules can be exercised without waiting on the ticker.
// In-flight entries are kept regardless of age: their firstFail is only written
// once the check completes, so evicting one would lose the concurrency count.
func (rl *RateLimiter) sweepExpired(now time.Time) {
	rl.mu.Lock()
	defer rl.mu.Unlock()

	for ip, a := range rl.attempts {
		if a.inFlight == 0 && !a.firstFail.IsZero() && now.Sub(a.firstFail) > rl.window {
			delete(rl.attempts, ip)
		}
	}
	for ip, a := range rl.abuse {
		if now.Sub(a.firstFail) > rl.window {
			delete(rl.abuse, ip)
		}
	}
	for ip, a := range rl.stalls {
		if now.Sub(a.firstFail) > rl.window {
			delete(rl.stalls, ip)
		}
	}
}

func (rl *RateLimiter) isAbuseRateLimited(ip string) bool {
	ip = limiterKey(ip)
	rl.mu.Lock()
	defer rl.mu.Unlock()
	a, ok := rl.abuse[ip]
	if !ok {
		// A source that can't be tracked is refused rather than waved through.
		return len(rl.abuse) >= rl.maxIPs
	}
	if time.Since(a.firstFail) > rl.window {
		delete(rl.abuse, ip)
		return false
	}
	return a.count >= rl.maxFails
}

func (rl *RateLimiter) recordAbuse(ip string) {
	ip = limiterKey(ip)
	rl.mu.Lock()
	defer rl.mu.Unlock()
	if rl.abuse == nil {
		rl.abuse = make(map[string]*ipAttempts)
	}
	a, ok := rl.abuse[ip]
	if !ok {
		if len(rl.abuse) >= rl.maxIPs {
			return
		}
		rl.abuse[ip] = &ipAttempts{count: 1, firstFail: time.Now()}
		return
	}
	if time.Since(a.firstFail) > rl.window {
		a.count = 1
		a.firstFail = time.Now()
		return
	}
	a.count++
}

// recordStall records a signed request whose body stalled past the pre-auth
// read deadline and reports whether the source is already at its stall limit
// within the window (or can't be tracked because the table is full). Stalls
// have their own budget so they never spend the credential-failure budget that
// gates enrollment and cold TOKEN_HASH recovery, yet one source still can't
// keep re-opening stalled uploads indefinitely.
func (rl *RateLimiter) recordStall(ip string) bool {
	ip = limiterKey(ip)
	rl.mu.Lock()
	defer rl.mu.Unlock()
	if rl.stalls == nil {
		rl.stalls = make(map[string]*ipAttempts)
	}
	now := time.Now()
	a, ok := rl.stalls[ip]
	if !ok {
		if len(rl.stalls) >= rl.maxIPs {
			return true
		}
		rl.stalls[ip] = &ipAttempts{count: 1, firstFail: now}
		return false
	}
	if now.Sub(a.firstFail) > rl.window {
		a.count = 1
		a.firstFail = now
		return false
	}
	if a.count >= rl.maxFails {
		return true
	}
	a.count++
	return false
}

// stallBudgetSpent reports whether the source has already used its stall budget
// within the window, without recording anything. Body admission consults it so
// an over-budget source is held to the reduced read allowance instead of
// holding a slot for a full read interval. A source the table has no room to
// track counts as spent, the way recordStall treats it: otherwise a flood of
// fresh sources would each get the full interval and only be refused after it.
func (rl *RateLimiter) stallBudgetSpent(ip string) bool {
	ip = limiterKey(ip)
	rl.mu.Lock()
	defer rl.mu.Unlock()
	a, ok := rl.stalls[ip]
	if !ok {
		return len(rl.stalls) >= rl.maxIPs
	}
	return time.Since(a.firstFail) <= rl.window && a.count >= rl.maxFails
}

// IsRateLimited returns true if the given IP has exceeded the failure threshold
// within the current window.
func (rl *RateLimiter) IsRateLimited(ip string) bool {
	ip = limiterKey(ip)
	rl.mu.Lock()
	defer rl.mu.Unlock()

	a, ok := rl.attempts[ip]
	if !ok {
		return false
	}

	if a.firstFail.IsZero() {
		return false
	}

	// If the window has expired, remove the entry and allow through when no
	// verification currently holds a reservation.
	if time.Since(a.firstFail) > rl.window {
		if a.inFlight == 0 {
			delete(rl.attempts, ip)
		} else {
			a.count = 0
			a.firstFail = time.Time{}
			a.recoveryUsed = false
		}
		return false
	}

	return a.count >= rl.maxFails
}

// tryBeginAuth atomically reserves one per-IP verification slot. It combines
// the failure-limit check with in-flight accounting so a concurrent cold-start
// burst cannot race every request past a completed-failure counter.
func (rl *RateLimiter) tryBeginAuth(ip string) bool {
	rl.mu.Lock()
	defer rl.mu.Unlock()
	return rl.tryBeginAuthLocked(ip)
}

func (rl *RateLimiter) tryBeginAuthLocked(ip string) bool {
	ip = limiterKey(ip)
	a, ok := rl.attempts[ip]
	if ok && !a.firstFail.IsZero() && time.Since(a.firstFail) > rl.window {
		a.count = 0
		a.firstFail = time.Time{}
		a.recoveryUsed = false
	}
	if !ok {
		if len(rl.attempts) >= rl.maxIPs {
			// Fail closed at capacity: a source that can't be tracked can't be
			// budgeted, so refusing it is the only way a flood of fresh
			// sources can't walk past the limiter. Tracked sources keep
			// working.
			return false
		}
		a = &ipAttempts{}
		rl.attempts[ip] = a
	}

	maxInFlight := rl.maxInFlight
	if maxInFlight <= 0 {
		maxInFlight = 2
	}
	if a.count >= rl.maxFails || a.inFlight >= maxInFlight {
		return false
	}
	a.inFlight++
	return true
}

// finishAuth releases a verification reservation and records a failed check.
// Successful checks do not consume the rolling failure budget.
func (rl *RateLimiter) finishAuth(ip string, success bool) {
	rl.mu.Lock()
	defer rl.mu.Unlock()
	rl.finishAuthLocked(ip, success)
}

func (rl *RateLimiter) finishAuthLocked(ip string, success bool) {
	ip = limiterKey(ip)
	a, ok := rl.attempts[ip]
	if !ok {
		return
	}
	if a.inFlight > 0 {
		a.inFlight--
	}
	if success {
		if a.count == 0 && a.inFlight == 0 {
			delete(rl.attempts, ip)
		}
		return
	}

	now := time.Now()
	if a.firstFail.IsZero() || now.Sub(a.firstFail) > rl.window {
		a.count = 1
		a.firstFail = now
		a.recoveryUsed = false
		return
	}
	a.count++
}

func (rl *RateLimiter) tryBeginEnrollment(ip string) bool {
	rl.mu.Lock()
	defer rl.mu.Unlock()

	maxInFlight := rl.maxEnrollmentInFlight
	if maxInFlight <= 0 {
		maxInFlight = defaultMaxEnrollmentInFlight
	}
	if rl.enrollmentInFlight >= maxInFlight || !rl.tryBeginAuthLocked(ip) {
		return false
	}
	rl.enrollmentInFlight++
	return true
}

func (rl *RateLimiter) finishEnrollment(ip string, success bool) {
	rl.mu.Lock()
	defer rl.mu.Unlock()

	if rl.enrollmentInFlight > 0 {
		rl.enrollmentInFlight--
	}
	rl.finishAuthLocked(ip, success)
}

const defaultMaxPreAuth = 16

// maxPreAuthFree bounds how many idle semaphores and release handles the
// limiter keeps for reuse. It is a cap on retained memory, not on concurrency.
const maxPreAuthFree = 64

type preAuthSem struct {
	slots chan struct{}
	refs  int
}

// preAuthHold is one granted slot. Its release is once-guarded and the hold is
// never reused, so a late second call can't free a slot someone else took.
type preAuthHold struct {
	rl   *RateLimiter
	sem  *preAuthSem
	key  string
	once sync.Once
}

// acquirePreAuth waits for one of the source's pre-verification slots. It
// returns a release func, or an error when ctx ends first. A request never
// gets refused for lack of a slot, it queues; the slots only bound how many
// of one source's unauthenticated reads and checks run at once. The entry is
// dropped when its last holder or waiter leaves, so the table can't grow past
// the requests in flight. Dropped entries (map entry and channel) go to a
// small free list, capped at maxPreAuthFree, so a source that comes and goes
// doesn't reallocate them. The returned release is idempotent.
func (rl *RateLimiter) acquirePreAuth(ctx context.Context, ip string) (func(), error) {
	key := limiterKey(ip)
	n := rl.maxPreAuth
	if n <= 0 {
		n = defaultMaxPreAuth
	}
	rl.preAuthMu.Lock()
	if rl.preAuth == nil {
		rl.preAuth = make(map[string]*preAuthSem)
	}
	e, ok := rl.preAuth[key]
	if !ok {
		e = rl.takeSemLocked(n)
		rl.preAuth[key] = e
	}
	e.refs++
	rl.preAuthMu.Unlock()

	select {
	case e.slots <- struct{}{}:
	case <-ctx.Done():
		rl.preAuthMu.Lock()
		rl.leaveSemLocked(key, e)
		rl.preAuthMu.Unlock()
		return nil, ctx.Err()
	}

	h := &preAuthHold{rl: rl, sem: e, key: key}
	return h.releaseSlot, nil
}

// takeSemLocked returns an idle semaphore with n slots, reusing a free one of
// the right size. preAuthMu must be held.
func (rl *RateLimiter) takeSemLocked(n int) *preAuthSem {
	for len(rl.preAuthFree) > 0 {
		last := len(rl.preAuthFree) - 1
		e := rl.preAuthFree[last]
		rl.preAuthFree[last] = nil
		rl.preAuthFree = rl.preAuthFree[:last]
		if cap(e.slots) == n {
			return e
		}
	}
	return &preAuthSem{slots: make(chan struct{}, n)}
}

// leaveSemLocked drops one reference to e. The last one removes the entry from
// the table and keeps the semaphore, which is empty by then, for reuse.
// preAuthMu must be held.
func (rl *RateLimiter) leaveSemLocked(key string, e *preAuthSem) {
	e.refs--
	if e.refs > 0 {
		return
	}
	delete(rl.preAuth, key)
	if len(rl.preAuthFree) < maxPreAuthFree {
		rl.preAuthFree = append(rl.preAuthFree, e)
	}
}

func (h *preAuthHold) releaseSlot() {
	h.once.Do(func() {
		rl := h.rl
		rl.preAuthMu.Lock()
		defer rl.preAuthMu.Unlock()
		<-h.sem.slots
		rl.leaveSemLocked(h.key, h.sem)
	})
}

// maxOverBudgetReads is how many pre-auth body reads one over-budget source may
// have in progress at once.
const maxOverBudgetReads = 1

// overBudgetReadFloor and overBudgetReadCeil clamp the read deadline an
// over-budget source gets. They are vars so tests can shrink them.
var (
	overBudgetReadFloor = 500 * time.Millisecond
	overBudgetReadCeil  = 2 * time.Second
)

// overBudgetReadDeadline is the body read deadline for a source that has spent
// its stall budget: a tenth of the normal interval, kept between the floor and
// the ceiling, and never longer than the normal interval itself. A promptly
// delivered request still fits; a stalled one frees its slot quickly.
func overBudgetReadDeadline() time.Duration {
	d := authBodyReadDeadline / 10
	d = max(d, overBudgetReadFloor)
	d = min(d, overBudgetReadCeil)
	return min(d, authBodyReadDeadline)
}

// tryAcquireOverBudgetRead takes the source's single reduced-allowance read, or
// reports false when it already has one in progress. The returned release is
// idempotent.
func (rl *RateLimiter) tryAcquireOverBudgetRead(ip string) (func(), bool) {
	key := limiterKey(ip)
	rl.preAuthMu.Lock()
	defer rl.preAuthMu.Unlock()
	if rl.overBudgetReads == nil {
		rl.overBudgetReads = make(map[string]int)
	}
	if rl.overBudgetReads[key] >= maxOverBudgetReads {
		return nil, false
	}
	rl.overBudgetReads[key]++
	var once sync.Once
	return func() {
		once.Do(func() {
			rl.preAuthMu.Lock()
			defer rl.preAuthMu.Unlock()
			// The cap is one read per source, so releasing it clears the entry.
			delete(rl.overBudgetReads, key)
		})
	}, true
}

// admitPreAuth acquires the source's pre-verification slot, waiting up to
// authBodyReadDeadline. If the wait times out it answers 503 with
// Retry-After and counts it where the old in-flight cap's rejections were
// counted. A client that goes away while waiting gets no response.
func (rl *RateLimiter) admitPreAuth(w http.ResponseWriter, r *http.Request, clientIP string, auditor *audit.Logger, reg *metrics.Registry) (func(), bool) {
	ctx, cancel := context.WithTimeout(r.Context(), authBodyReadDeadline)
	defer cancel()
	release, err := rl.acquirePreAuth(ctx, clientIP)
	if err == nil {
		return release, true
	}
	if r.Context().Err() != nil {
		return nil, false
	}
	auditor.RateLimited(clientIP, r.Method, r.URL.Path)
	if reg != nil {
		reg.IncRequest(r.Method, http.StatusServiceUnavailable)
		reg.IncRateLimited()
	}
	w.Header().Set("Retry-After", "1")
	rejectUnadmitted(w, r, "too many concurrent requests from this source", http.StatusServiceUnavailable)
	return nil, false
}

// recordAuthFailure records a failed credential check and reports whether the
// source is locked out: already at the failure limit within its window, or
// unable to be tracked because the table is full. A locked-out source's
// failure is not counted again, so a lockout can't be extended by hammering it.
// It is only ever called for requests whose credentials did not verify; a
// request with valid credentials never reaches it.
func (rl *RateLimiter) recordAuthFailure(ip string) bool {
	key := limiterKey(ip)
	rl.mu.Lock()
	defer rl.mu.Unlock()

	now := time.Now()
	a, ok := rl.attempts[key]
	if !ok {
		if len(rl.attempts) >= rl.maxIPs {
			return true
		}
		rl.attempts[key] = &ipAttempts{count: 1, firstFail: now}
		return false
	}
	if a.firstFail.IsZero() || now.Sub(a.firstFail) > rl.window {
		a.count = 1
		a.firstFail = now
		a.recoveryUsed = false
		return false
	}
	if a.count >= rl.maxFails {
		return true
	}
	a.count++
	return false
}

// lockedOut reports, without changing any state, whether recordAuthFailure
// would currently treat ip as locked out: at the failure limit within its
// window, or unable to be tracked because the table is full.
func (rl *RateLimiter) lockedOut(ip string) bool {
	key := limiterKey(ip)
	rl.mu.Lock()
	defer rl.mu.Unlock()
	a, ok := rl.attempts[key]
	if !ok {
		return len(rl.attempts) >= rl.maxIPs
	}
	if a.firstFail.IsZero() || time.Since(a.firstFail) > rl.window {
		return false
	}
	return a.count >= rl.maxFails
}

// recoveryAvailable reports, without changing state, whether ip is a tracked,
// locked-out source whose window's cold recovery comparison is still unspent.
// A source that can't be tracked (table full) never has one.
func (rl *RateLimiter) recoveryAvailable(ip string) bool {
	rl.mu.Lock()
	defer rl.mu.Unlock()
	a, ok := rl.attempts[limiterKey(ip)]
	return ok && rl.inLockedWindow(a) && !a.recoveryUsed
}

// reserveRecovery atomically takes the one cold recovery comparison a tracked,
// locked-out source gets per failure window. It returns the window the
// reservation belongs to, which releaseRecovery needs to hand it back.
func (rl *RateLimiter) reserveRecovery(ip string) (time.Time, bool) {
	rl.mu.Lock()
	defer rl.mu.Unlock()
	a, ok := rl.attempts[limiterKey(ip)]
	if !ok || !rl.inLockedWindow(a) || a.recoveryUsed {
		return time.Time{}, false
	}
	a.recoveryUsed = true
	return a.firstFail, true
}

// releaseRecovery returns a reservation that never reached a credential
// comparison (the agent's cold capacity was full). A reservation from an
// earlier window is ignored.
func (rl *RateLimiter) releaseRecovery(ip string, window time.Time) {
	rl.mu.Lock()
	defer rl.mu.Unlock()
	if a, ok := rl.attempts[limiterKey(ip)]; ok && a.firstFail.Equal(window) {
		a.recoveryUsed = false
	}
}

// lockedComparison is a comparison reserved for a locked-out source, so it can
// be handed back.
type lockedComparison struct {
	key    string
	window time.Time
	held   bool
	// overflow marks a charge to the shared allowance of untracked sources,
	// which window identifies by its start.
	overflow bool
}

// overflowWindowOpen starts a fresh shared window for untracked sources when
// the last one has run out, and reports the one in force. The caller holds
// rl.mu.
func (rl *RateLimiter) overflowWindowOpen(now time.Time) time.Time {
	if rl.overflowStart.IsZero() || now.Sub(rl.overflowStart) > rl.window {
		rl.overflowStart = now
		rl.overflowCompares = 0
	}
	return rl.overflowStart
}

// reserveLockedComparison charges one bearer comparison to a locked-out
// source before it runs. Past the failure limit, a wrong guess is answered 429
// without being counted, so without a bound the source could keep testing
// guesses all window. A locked-out source gets as many further comparisons per
// window as its failure limit, reserved under the limiter mutex so concurrent
// requests can't overshoot it. It reports false once those are spent, and the
// caller must refuse the request without comparing anything. A source that is
// not locked out holds no reservation and is not bounded here: its failures
// are counted as they happen. A source the full table cannot track is treated
// as locked out, and every such source draws from one shared allowance of the
// same size per window, so a flood of fresh addresses can't test guesses
// without limit either.
func (rl *RateLimiter) reserveLockedComparison(ip string) (lockedComparison, bool) {
	key := limiterKey(ip)
	rl.mu.Lock()
	defer rl.mu.Unlock()
	a, ok := rl.attempts[key]
	if !ok && len(rl.attempts) >= rl.maxIPs {
		window := rl.overflowWindowOpen(time.Now())
		if rl.overflowCompares >= rl.maxFails {
			return lockedComparison{}, false
		}
		rl.overflowCompares++
		return lockedComparison{window: window, held: true, overflow: true}, true
	}
	if !ok || !rl.inLockedWindow(a) {
		return lockedComparison{}, true
	}
	if !a.lockedWindow.Equal(a.firstFail) {
		a.lockedWindow = a.firstFail
		a.lockedCompares = 0
	}
	if a.lockedCompares >= rl.maxFails {
		return lockedComparison{}, false
	}
	a.lockedCompares++
	return lockedComparison{key: key, window: a.firstFail, held: true}, true
}

// releaseLockedComparison hands back a reservation whose comparison succeeded
// or never ran, so a correct credential never spends the allowance. A
// reservation from an earlier window is ignored; failures stay charged.
func (rl *RateLimiter) releaseLockedComparison(c lockedComparison) {
	if !c.held {
		return
	}
	rl.mu.Lock()
	defer rl.mu.Unlock()
	if c.overflow {
		if rl.overflowStart.Equal(c.window) && rl.overflowCompares > 0 {
			rl.overflowCompares--
		}
		return
	}
	if a, ok := rl.attempts[c.key]; ok && a.lockedWindow.Equal(c.window) && a.lockedCompares > 0 {
		a.lockedCompares--
	}
}

// inLockedWindow reports whether a is at the failure limit inside its window.
// The caller holds rl.mu.
func (rl *RateLimiter) inLockedWindow(a *ipAttempts) bool {
	return !a.firstFail.IsZero() && time.Since(a.firstFail) <= rl.window && a.count >= rl.maxFails
}

// RecordFailure records a failed authentication attempt for the given IP.
// If the total number of tracked IPs exceeds the limit, the failure is silently
// dropped to prevent memory exhaustion. The admission check refuses untracked
// sources at that point, so a dropped failure never lets one through.
func (rl *RateLimiter) RecordFailure(ip string) {
	ip = limiterKey(ip)
	rl.mu.Lock()
	defer rl.mu.Unlock()

	if len(rl.attempts) >= rl.maxIPs {
		return
	}

	a, ok := rl.attempts[ip]
	if !ok {
		rl.attempts[ip] = &ipAttempts{count: 1, firstFail: time.Now()}
		return
	}

	// If the window has expired, start a new one.
	if time.Since(a.firstFail) > rl.window {
		a.count = 1
		a.firstFail = time.Now()
		a.recoveryUsed = false
		return
	}

	a.count++
}

// rateLimitOnly wraps a handler with rate limiting (by IP) but no auth check.
// This is used for the enrollment endpoint which does its own credential
// check. Authentication failures and malformed-body abuse are tracked in
// distinct rolling windows.
// reg receives request counters and duration histograms; it may be nil.
func (rl *RateLimiter) rateLimitOnly(next http.Handler, reg *metrics.Registry) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		clientIP := rl.clientIP(r)
		if rl.isAbuseRateLimited(clientIP) || !rl.tryBeginEnrollment(clientIP) {
			if reg != nil {
				reg.IncRequest(r.Method, http.StatusTooManyRequests)
				reg.IncRateLimited()
			}
			rejectUnadmitted(w, r, "too many requests", http.StatusTooManyRequests)
			return
		}
		rw := &statusRecorder{ResponseWriter: w, code: http.StatusOK}
		defer func() {
			rl.finishEnrollment(clientIP, rw.code != http.StatusUnauthorized)
		}()
		if reg != nil {
			reg.IncInFlight()
			defer reg.DecInFlight()
		}
		next.ServeHTTP(rw, r)
		switch rw.code {
		case http.StatusBadRequest, http.StatusRequestTimeout, http.StatusRequestEntityTooLarge:
			rl.recordAbuse(clientIP)
		}
		if reg != nil {
			reg.IncRequest(r.Method, rw.code)
			reg.ObserveRequestDuration(time.Since(start).Seconds())
		}
	})
}

// Ed25519Config holds the optional Ed25519 verifier parameters for
// AuthMiddlewareWithEd25519. When Registry is nil the Ed25519 path is skipped.
type Ed25519Config struct {
	Registry       *auth.KeyRegistry
	Nonces         *auth.NonceLRU
	MaxSkewSeconds int
}

const (
	// maxSignedBodyBytes caps the body buffered for signature verification on
	// every route except compose.
	maxSignedBodyBytes = 1 << 20
	// maxSignedComposeBodyBytes matches handleCompose's own 32 MiB cap, so a
	// large compose deploy can be signed and still reach the handler.
	maxSignedComposeBodyBytes = 32 << 20
	// maxLargeSignedBodies bounds how many compose-sized bodies are buffered
	// at once, agent-wide. Buffering happens before the signature is checked,
	// so without it unauthenticated callers could pin 32 MiB each.
	maxLargeSignedBodies = 4
	// maxLargeSignedBodiesPerSource caps how many of those slots one source
	// can hold at once. The pool is agent-wide and each slot is held for as
	// long as the body trickles in, so without a per-source cap one
	// unauthenticated address could occupy every slot and turn every other
	// controller's large compose upload away with 503.
	maxLargeSignedBodiesPerSource = 1
	composePath                   = "/_portwing/compose"
)

// largeSignedBodySlots holds one token per compose-sized signed body being
// buffered.
var largeSignedBodySlots = make(chan struct{}, maxLargeSignedBodies)

// wantsLargeSignedBody reports whether r is a compose request whose body may
// exceed the default signed-body cap: it declares more than the default, or
// its length is unknown (chunked).
func wantsLargeSignedBody(r *http.Request) bool {
	return r.Method == http.MethodPost && r.URL.Path == composePath &&
		(r.ContentLength > maxSignedBodyBytes || r.ContentLength < 0)
}

// tryAcquireLargeSignedBody takes one agent-wide large-body slot on behalf of
// ip, without blocking. It refuses when the source already holds
// maxLargeSignedBodiesPerSource slots or the pool is full. The returned func
// frees the slot and is safe to call more than once.
func (rl *RateLimiter) tryAcquireLargeSignedBody(ip string) (func(), bool) {
	key := limiterKey(ip)
	rl.largeBodyMu.Lock()
	defer rl.largeBodyMu.Unlock()
	if rl.largeBody[key] >= maxLargeSignedBodiesPerSource {
		return nil, false
	}
	select {
	case largeSignedBodySlots <- struct{}{}:
	default:
		return nil, false
	}
	if rl.largeBody == nil {
		rl.largeBody = make(map[string]int)
	}
	rl.largeBody[key]++
	var once sync.Once
	return func() {
		once.Do(func() {
			<-largeSignedBodySlots
			rl.largeBodyMu.Lock()
			defer rl.largeBodyMu.Unlock()
			// The cap is one body per source, so releasing it clears the entry.
			delete(rl.largeBody, key)
		})
	}, true
}

const (
	// defaultPreAuthBodyBudget is the agent-wide pool for bodies buffered
	// before a signed request is verified.
	// It is sized so a source's quarter still holds one full 32 MiB compose
	// upload.
	defaultPreAuthBodyBudget int64 = 128 << 20
	// preAuthBodyShareDivisor sets one source's cap on that pool: a source
	// (an IPv4 address or an IPv6 /64) may hold at most 1/4 of it, so no
	// single source can starve the others.
	preAuthBodyShareDivisor = 4
)

// SetPreAuthBodyBudget sets the agent-wide pool of bytes that unauthenticated
// signed requests may reserve for buffering their bodies. Zero keeps the
// default (128 MiB) and a negative value disables the pool. Call it before the
// limiter serves requests.
func (rl *RateLimiter) SetPreAuthBodyBudget(n int64) {
	rl.bodyBudgetMu.Lock()
	defer rl.bodyBudgetMu.Unlock()
	rl.bodyBudget = n
}

// preAuthBodyWant is how many bytes a signed request may buffer: its declared
// length when that is known and under the cap, otherwise the cap it will be
// read under.
func preAuthBodyWant(r *http.Request) int64 {
	limit := int64(maxSignedBodyBytes)
	if wantsLargeSignedBody(r) {
		limit = maxSignedComposeBodyBytes
	}
	if r.ContentLength > 0 && r.ContentLength < limit {
		return r.ContentLength
	}
	return limit
}

// preAuthBodyGrant is the pool charge a signed request takes up front, and the
// step its charge grows by as body bytes arrive. A caller that declares a big
// body but sends almost nothing holds only this much.
const preAuthBodyGrant int64 = 64 << 10

// errPreAuthBodyRefused is what the counting reader returns when the pool
// refuses the next step of growth, so the middleware can answer it the way it
// answers a refusal before the read.
var errPreAuthBodyRefused = errors.New("pre-auth body pool refused growth")

// preAuthBodyCharge is one request's hold on the pre-auth body pool. It starts
// at a small grant and grows as the body arrives, never past want. held is
// changed only under the limiter's bodyBudgetMu but is atomic so the reader can
// check it without the lock; disabled is fixed at creation, and the other
// fields are guarded by bodyBudgetMu.
type preAuthBodyCharge struct {
	rl       *RateLimiter
	key      string
	want     int64
	held     atomic.Int64
	disabled bool
	released bool
}

// preAuthBodyFits reports whether a body of up to want bytes is within one
// source's share of the pool. It takes nothing, so it can run before
// admission.
func (rl *RateLimiter) preAuthBodyFits(want int64) bool {
	rl.bodyBudgetMu.Lock()
	defer rl.bodyBudgetMu.Unlock()
	total := rl.poolTotalLocked()
	if total < 0 {
		return true
	}
	return max(want, 1) <= max(total/preAuthBodyShareDivisor, 1)
}

// beginPreAuthBody opens a charge for a body of up to want bytes from ip,
// without blocking. It refuses a request bigger than the per-source share
// outright, without taking anything, and otherwise takes min(want,
// preAuthBodyGrant) if the source and the pool have room for it. A disabled
// pool never refuses.
func (rl *RateLimiter) beginPreAuthBody(ip string, want int64) (*preAuthBodyCharge, bool) {
	rl.bodyBudgetMu.Lock()
	defer rl.bodyBudgetMu.Unlock()
	total := rl.poolTotalLocked()
	if total < 0 {
		return &preAuthBodyCharge{rl: rl, disabled: true}, true
	}
	share := max(total/preAuthBodyShareDivisor, 1)
	n := max(want, 1)
	if n > share {
		return nil, false
	}
	c := &preAuthBodyCharge{rl: rl, key: limiterKey(ip), want: n}
	if !c.tryAddLocked(min(n, preAuthBodyGrant)) {
		return nil, false
	}
	return c, true
}

// poolTotalLocked is the pool size in force: the default when unset, negative
// when disabled.
func (rl *RateLimiter) poolTotalLocked() int64 {
	if rl.bodyBudget == 0 {
		return defaultPreAuthBodyBudget
	}
	return rl.bodyBudget
}

// tryAddLocked charges delta more bytes to the source and the pool, refusing
// when either would pass its limit. Callers hold bodyBudgetMu.
func (c *preAuthBodyCharge) tryAddLocked(delta int64) bool {
	rl := c.rl
	total := rl.poolTotalLocked()
	share := max(total/preAuthBodyShareDivisor, 1)
	if rl.bodyBySource[c.key]+delta > share || rl.bodyReserved+delta > total {
		return false
	}
	if rl.bodyBySource == nil {
		rl.bodyBySource = make(map[string]int64)
	}
	rl.bodyBySource[c.key] += delta
	rl.bodyReserved += delta
	c.held.Add(delta)
	return true
}

// grow makes the charge cover read bytes of body. It takes a full grant at a
// time, or just what is needed when a grant doesn't fit, and refuses when the
// body has passed want or neither fits the source's share and the pool.
func (c *preAuthBodyCharge) grow(read int64) bool {
	// Most reads land inside what the charge already holds, so check that
	// without the pool-wide lock. release zeroes held, so a released charge
	// never passes this for a body with bytes in it.
	if c.disabled || read <= c.held.Load() {
		return true
	}
	c.rl.bodyBudgetMu.Lock()
	defer c.rl.bodyBudgetMu.Unlock()
	if c.released {
		return false
	}
	held := c.held.Load()
	if read <= held {
		return true
	}
	if read > c.want {
		return false
	}
	target := min(c.want, max(held+preAuthBodyGrant, read))
	if c.tryAddLocked(target - held) {
		return true
	}
	return target > read && c.tryAddLocked(read-held)
}

// release returns everything the charge holds. It is idempotent and must run on
// every exit path.
func (c *preAuthBodyCharge) release() {
	c.rl.bodyBudgetMu.Lock()
	defer c.rl.bodyBudgetMu.Unlock()
	if c.released || c.disabled {
		c.released = true
		return
	}
	c.released = true
	held := c.held.Swap(0)
	c.rl.bodyReserved -= held
	if c.rl.bodyBySource[c.key] -= held; c.rl.bodyBySource[c.key] <= 0 {
		delete(c.rl.bodyBySource, c.key)
	}
}

// preAuthBodyReader charges a request's pool hold as its body arrives. It sits
// over the size-capped, deadline-bound reader, so what it counts is what
// verification reads.
type preAuthBodyReader struct {
	rc     io.ReadCloser
	charge *preAuthBodyCharge
	read   int64
}

func (p *preAuthBodyReader) Read(b []byte) (int, error) {
	n, err := p.rc.Read(b)
	if n > 0 {
		p.read += int64(n)
		if !p.charge.grow(p.read) {
			return 0, errPreAuthBodyRefused
		}
	}
	return n, err
}

func (p *preAuthBodyReader) Close() error { return p.rc.Close() }

// authBodyReadDeadline bounds how long the Ed25519 auth path may block
// reading the (MaxBytesReader-capped) request body. This read happens before
// tryBeginAuth's per-IP concurrency gate, so without a deadline an
// unauthenticated caller could drip a signature-headed body slowly and pin
// a goroutine indefinitely, exhausting fds/goroutines with no credentials.
// Matches ReadHeaderTimeout in http.go: by the time headers (including the
// signature headers) have already arrived, reading up to 1 MiB of body
// should comfortably finish within the same 10 s budget.
// A var, not a const, so tests can shrink it rather than waiting out the
// real deadline.
var authBodyReadDeadline = 10 * time.Second

// isDeadlineExceeded reports whether err was caused by the read deadline set
// via http.ResponseController.SetReadDeadline, as opposed to some other I/O
// error (e.g. a reset connection) or the MaxBytesReader size cap.
func isDeadlineExceeded(err error) bool {
	return errors.Is(err, os.ErrDeadlineExceeded)
}

// rejectNoCredentials answers a request that presented no usable credential:
// it counts toward the source's failure budget, is audited and metered, and
// gets a 401 without any derivation having run.
func rejectNoCredentials(w http.ResponseWriter, r *http.Request, rl *RateLimiter, clientIP string, auditor *audit.Logger, reg *metrics.Registry) {
	if rl.recordAuthFailure(clientIP) {
		rejectLockedOut(w, r, clientIP, auditor, reg)
		return
	}
	slog.Warn("authentication failed: no credentials presented", "ip", applog.Sanitize(clientIP))
	auditor.AuthFailure(clientIP, r.Method, r.URL.Path)
	if reg != nil {
		reg.IncRequest(r.Method, http.StatusUnauthorized)
		reg.IncAuthFailure("no_credentials")
	}
	rejectUnadmitted(w, r, "unauthorized", http.StatusUnauthorized)
}

// rejectUnadmitted answers a request that was turned away before its body was
// read. net/http drains an unread request body once the handler returns
// (server.go's finishRequest, then transfer.go's body.Close), and that drain
// has no deadline of its own, so a declared-but-never-sent body pins the
// handler goroutine there indefinitely — exactly what an admission rejection
// exists to prevent. An already-elapsed read deadline aborts the drain on its
// first read from the connection, and "Connection: close" stops the connection
// being reused with a half-sent body still on the wire. HTTP/2 deadlines are
// stream-scoped; closing the shared connection would disrupt other requests.
func rejectUnadmitted(w http.ResponseWriter, r *http.Request, message string, status int) {
	// Best effort: a ResponseWriter with no underlying connection to bound
	// (httptest.ResponseRecorder, some wrappers) reports ErrNotSupported and
	// has no drain to abort either.
	_ = http.NewResponseController(w).SetReadDeadline(time.Now())
	if r.ProtoMajor == 1 {
		w.Header().Set("Connection", "close")
	}
	http.Error(w, message, status)
}

// boundPreAuthBody gives every request that declares a body (including chunked,
// ContentLength -1) a read deadline before any routing happens. ServeMux
// answers path-cleaning and trailing-slash redirects, and 404/405 replies,
// without running a Portwing handler, and net/http then discards the unsent
// body with no deadline of its own. A peer that declares a body and never sends
// it would pin the connection indefinitely without credentials. The deadline
// makes that discard time out, and net/http closes the connection after the
// reply.
//
// Handlers that read bodies on purpose replace or clear the deadline: the
// signed path sets its own, enrollment sets its own, and an authenticated
// request clears it (clearPreAuthDeadline) before the downstream handler runs,
// so uploads, hijacked streams and compose keep their unbounded semantics.
// It is not armed for bodyless requests: an expiring deadline during net/http's
// background read would cancel the request context.
//
// "OPTIONS *" (any method with the asterisk-form target) is answered here with
// the same bounded rejection. net/http's own handler for it reads a declared
// body without a deadline, and ServeMux's 400 for it would still drain.
func boundPreAuthBody(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.RequestURI == "*" {
			rejectUnadmitted(w, r, "unsupported request target", http.StatusBadRequest)
			return
		}
		if r.ContentLength != 0 {
			_ = http.NewResponseController(w).SetReadDeadline(time.Now().Add(authBodyReadDeadline))
		} else {
			// The server's ReadTimeout covers the whole request. With no body
			// to read it has nothing to bound, and left armed it would expire
			// under a slow handler and cancel the request context.
			clearPreAuthDeadline(w)
		}
		next.ServeHTTP(w, r)
	})
}

// clearPreAuthDeadline removes the deadline boundPreAuthBody armed, once a
// request is authenticated and its handler may read the body at its own pace.
func clearPreAuthDeadline(w http.ResponseWriter) {
	_ = http.NewResponseController(w).SetReadDeadline(time.Time{})
}

// rejectSignatureFailure answers a request whose signature check failed with
// 401 and its X-Portwing-Reason, or with the lockout 429 once the source has
// spent its failure budget. bodyRead says whether the request body was
// consumed: when it wasn't, the reply must not leave net/http draining it
// without a deadline.
func rejectSignatureFailure(w http.ResponseWriter, r *http.Request, rl *RateLimiter, clientIP string, auditor *audit.Logger, reg *metrics.Registry, err error, bodyRead bool) {
	reason := auth.ReasonFor(err)
	// A full nonce cache is the agent's own capacity limit, not a
	// credential failure, so it must not spend the IP's failure
	// budget or a busy controller would lock itself out with 429.
	if !errors.Is(err, auth.ErrNonceCapacity) && rl.recordAuthFailure(clientIP) {
		rejectLockedOut(w, r, clientIP, auditor, reg)
		return
	}
	slog.Warn("ed25519 authentication failed",
		"ip", applog.Sanitize(clientIP), "reason", applog.Sanitize(reason))
	auditor.AuthFailure(clientIP, r.Method, r.URL.Path)
	if reg != nil {
		reg.IncRequest(r.Method, http.StatusUnauthorized)
		reg.IncAuthFailure(reason)
	}
	setAuthReason(w.Header(), reason)
	if bodyRead {
		http.Error(w, auth.RejectionDetail(err), http.StatusUnauthorized)
		return
	}
	rejectUnadmitted(w, r, auth.RejectionDetail(err), http.StatusUnauthorized)
}

// authDisabled is the one place the server decides authentication is off: no
// token verifier and no Ed25519 key registry. NewServer's fail-closed check, the
// auth middleware's pass-through, and the Host check all use it.
func authDisabled(verifier tokenVerifier, ed Ed25519Config) bool {
	return verifier == nil && ed.Registry == nil
}

// AuthMiddlewareWithEd25519 validates raw or Argon2id credentials and supports
// an optional Ed25519 verification path. When a request carries X-Portwing-Signature,
// it is verified via Ed25519;
// otherwise the request falls through to the token verifier. Either path must
// succeed for the request to proceed.
//
// The body is consumed and buffered for signature verification; the downstream
// handler sees a fresh reader.
// reg receives request/auth/rate-limit counters and duration histograms;
// it may be nil (metrics are skipped in that case).
func (rl *RateLimiter) AuthMiddlewareWithEd25519(
	verifier tokenVerifier,
	ed Ed25519Config,
	auditor *audit.Logger,
	reg *metrics.Registry,
	next http.Handler,
) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()

		// No authentication configured - pass through.
		if authDisabled(verifier, ed) {
			clearPreAuthDeadline(w)
			rw := &statusRecorder{ResponseWriter: w, code: http.StatusOK}
			if reg != nil {
				reg.IncInFlight()
				defer reg.DecInFlight()
			}
			serveRecorded(next, rw, r, func() {
				auditor.APIRequest("", r.Method, r.URL.Path, audit.OutcomeAllowed, rw.code, ms(start))
				if reg != nil {
					reg.IncRequest(r.Method, rw.code)
					reg.ObserveRequestDuration(time.Since(start).Seconds())
				}
			})
			return
		}

		clientIP := rl.clientIP(r)

		// Credentials are checked before the lockout applies, so one noisy
		// client behind a shared address doesn't stop the controller's valid
		// credential from being checked. That is bounded: a bearer is refused
		// once the source's comparison allowance is spent, while signatures
		// and the cold recovery still work. The limiter decides how a failed check is answered (401,
		// or 429 once the source is locked out). For a bearer credential it
		// also bounds how many further comparisons a locked-out source gets
		// per window; a signature has no such bound, since it is verified
		// against a public key and can't be guessed.

		// If Ed25519 is configured and the request carries a signature, use
		// that path exclusively. Reading the body first is required because
		// VerifyRequest needs it for the canonical message.
		if ed.Registry != nil && auth.HasSignature(r.Header) {
			// Buffer the body. The signature covers its SHA-256, so it has to be
			// held whole to verify. It is capped at 1 MiB, or 32 MiB for a
			// compose request that declares more (bounded agent-wide by
			// largeSignedBodySlots); MaxBytesReader also closes the connection
			// on overflow, preventing slow-drip memory exhaustion.
			// A source that has spent its stall budget gets a reduced
			// allowance instead of a blanket refusal: one body read at a time,
			// on a short deadline. A promptly delivered signed request from a
			// shared address still verifies, but the source can't hold a slot
			// for another full read interval. A second concurrent read is
			// refused.
			//
			// The signature headers are checked first, before any body bytes
			// are reserved or read, so a request with an unknown key or
			// malformed signature metadata is answered the way verification
			// would answer it without ever holding pool bytes, a slot or a
			// read.
			//
			// The body is then charged to the agent-wide pool, with each
			// source held to a fraction of it. A request that declares more
			// than its source's share is refused before anything is read, and
			// the rest take only a small grant up front and grow the charge
			// as bytes arrive, so a caller that declares a big body and sends
			// little holds little. A source that can't get its share is
			// refused like any other pre-auth overload, mid-read included.
			// The grant is taken only once the request holds its per-source
			// slot, so a source holds grants for at most as many requests as
			// it has slots, however many connections it opens and leaves
			// idle behind the admission queue. The charge lasts until
			// verification ends, the same as that slot. A large compose body
			// is charged after it also wins its large slot, so a second large
			// body from one source is still turned away by that slot first.
			releaseBytes := func() {}
			defer func() { releaseBytes() }()
			var bodyCharge *preAuthBodyCharge
			reserveBody := func() bool {
				charge, ok := rl.beginPreAuthBody(clientIP, preAuthBodyWant(r))
				if ok {
					bodyCharge = charge
					releaseBytes = charge.release
				}
				return ok
			}
			hasBody := r.Body != nil && r.Body != http.NoBody
			if hasBody {
				if err := auth.PrecheckSignatureHeaders(r, ed.Registry); err != nil {
					rejectSignatureFailure(w, r, rl, clientIP, auditor, reg, err, false)
					return
				}
			}
			// A body bigger than the source's share can never be charged.
			// This check takes nothing, so it runs before admission.
			if hasBody && !wantsLargeSignedBody(r) && !rl.preAuthBodyFits(preAuthBodyWant(r)) {
				rejectLockedOut(w, r, clientIP, auditor, reg)
				return
			}
			readDeadline := authBodyReadDeadline
			var releaseOverBudget func()
			defer func() {
				if releaseOverBudget != nil {
					releaseOverBudget()
				}
			}()
			// takeOverBudgetRead moves a source whose stall budget is spent
			// onto the reduced read allowance, unless this request already
			// holds one. It runs before admission and again after it, because
			// admission can wait behind the source's other requests, and those
			// can spend the budget meanwhile. It reports false when the
			// source's one reduced read is taken.
			takeOverBudgetRead := func() bool {
				if releaseOverBudget != nil || !hasBody || !rl.stallBudgetSpent(clientIP) {
					return true
				}
				release, ok := rl.tryAcquireOverBudgetRead(clientIP)
				if !ok {
					return false
				}
				releaseOverBudget = release
				readDeadline = overBudgetReadDeadline()
				return true
			}
			if !takeOverBudgetRead() {
				rejectLockedOut(w, r, clientIP, auditor, reg)
				return
			}
			releaseSlot, admitted := rl.admitPreAuth(w, r, clientIP, auditor, reg)
			if !admitted {
				return
			}
			releasePreAuth := func() {
				releaseSlot()
				releaseBytes()
				if releaseOverBudget != nil {
					releaseOverBudget()
				}
			}
			// The per-source pre-auth slot covers only the read and verify
			// phase, so it is released as soon as verification ends. The
			// large-body slot is different: it bounds resident memory, and the
			// buffered body stays referenced by the request until the
			// downstream handler returns, so that slot is held for the whole
			// request.
			defer releasePreAuth()
			var body []byte
			if r.Body != nil {
				limit := int64(maxSignedBodyBytes)
				if hasBody && !wantsLargeSignedBody(r) && !reserveBody() {
					rejectLockedOut(w, r, clientIP, auditor, reg)
					return
				}
				if wantsLargeSignedBody(r) {
					releaseLarge, ok := rl.tryAcquireLargeSignedBody(clientIP)
					if !ok {
						w.Header().Set("Retry-After", "1")
						rejectUnadmitted(w, r, "too many large requests in progress", http.StatusServiceUnavailable)
						return
					}
					defer releaseLarge()
					if !reserveBody() {
						rejectLockedOut(w, r, clientIP, auditor, reg)
						return
					}
					limit = maxSignedComposeBodyBytes
				}
				r.Body = http.MaxBytesReader(w, r.Body, limit)
				if bodyCharge != nil {
					r.Body = &preAuthBodyReader{rc: r.Body, charge: bodyCharge}
				}

				// The stall table can have filled while this request waited for
				// admission or its large slot. Check again before the read
				// starts, so it doesn't get the full interval it would then
				// be refused after.
				if !takeOverBudgetRead() {
					rejectLockedOut(w, r, clientIP, auditor, reg)
					return
				}

				// Deadline the read itself, not just its size: a slow drip
				// under the 1 MiB cap would otherwise pin this goroutine for
				// as long as it liked, holding the slot reserved above.
				rc := http.NewResponseController(w)
				if err := rc.SetReadDeadline(time.Now().Add(readDeadline)); err != nil {
					slog.Warn("setting auth body read deadline", "error", err)
				}
				var err error
				body, err = io.ReadAll(r.Body)
				if err != nil {
					// Closing a body net/http still has bytes for reads the
					// remainder (up to 256 KiB, or any chunked rest) to keep
					// the connection reusable, and that read waits out the
					// deadline still armed. A refused or half-sent body must
					// not hold its reply or its pool charge for that long, so
					// expire the deadline before the Close.
					_ = rc.SetReadDeadline(time.Now())
				}
				if closeErr := r.Body.Close(); closeErr != nil && err == nil {
					slog.Warn("closing request body", "error", closeErr)
				}
				// Clear the deadline so it doesn't linger onto downstream
				// handlers, some of which are deliberately unbounded
				// streaming endpoints (logs, events, stats, exec).
				if clearErr := rc.SetReadDeadline(time.Time{}); clearErr != nil {
					slog.Warn("clearing auth body read deadline", "error", clearErr)
				}
				if err != nil {
					if errors.Is(err, errPreAuthBodyRefused) {
						// The pool had no room for the next bytes of this
						// body. That is the same overload as a refusal before
						// the read, not a stall or a credential failure.
						rejectLockedOut(w, r, clientIP, auditor, reg)
						return
					}
					if isDeadlineExceeded(err) {
						// A stalled body is not a credential failure: it must
						// not spend the failure budget, or a slow controller
						// would lock itself out of enrollment and TOKEN_HASH
						// recovery. It has its own budget so one source still
						// can't keep re-opening stalled uploads indefinitely.
						// The body is half-sent, so the reply must not wait on
						// net/http draining it.
						if rl.recordStall(clientIP) {
							rejectLockedOut(w, r, clientIP, auditor, reg)
							return
						}
						rejectUnadmitted(w, r, "request body read timed out", http.StatusRequestTimeout)
						return
					}
					var tooLarge *http.MaxBytesError
					if errors.As(err, &tooLarge) {
						http.Error(w, "request body too large", http.StatusRequestEntityTooLarge)
						return
					}
					// The client reset the connection or sent malformed
					// chunking. That counts toward the stall budget like a
					// body that timed out, however soon it happens: a key ID
					// isn't secret, so a caller without the key can reach
					// this read with a forged signature, and aborting just
					// ahead of any threshold would make re-opening free and
					// let a few sources hold the pool indefinitely.
					if rl.recordStall(clientIP) {
						rejectLockedOut(w, r, clientIP, auditor, reg)
						return
					}
					rejectUnadmitted(w, r, "request body read failed", http.StatusBadRequest)
					return
				}
				// Restore for downstream handlers. An empty body stays
				// http.NoBody: a zero-length reader would make the proxy's
				// outbound request chunked, and dockerd rejects a bodyless
				// POST like /containers/{id}/start that way.
				if len(body) == 0 {
					r.Body = http.NoBody
				} else {
					r.Body = io.NopCloser(bytes.NewReader(body))
				}
			}

			skew := ed.MaxSkewSeconds
			if skew <= 0 {
				skew = 60
			}
			verified, err := auth.VerifyRequestDetailed(r, body, ed.Registry, ed.Nonces, skew)
			releasePreAuth()
			keyID := verified.KeyID
			if err != nil {
				rejectSignatureFailure(w, r, rl, clientIP, auditor, reg, err, true)
				return
			}
			if verified.NewlyLocked {
				slog.Info("ed25519 key locked to signature version 3: v2 and legacy signatures are now refused for it",
					"key_id", applog.Sanitize(keyID))
				auditor.SignatureLock(clientIP, "lock", keyID, audit.OutcomeAllowed)
			}
			if verified.LockErr != nil {
				slog.Error("persisting signature version lock failed; the lock holds until restart",
					"key_id", applog.Sanitize(keyID), "error", applog.Sanitize(verified.LockErr.Error()))
			}
			slog.Debug("ed25519 authentication succeeded", "key_id", applog.Sanitize(keyID), "ip", applog.Sanitize(clientIP))
			role := verified.Role
			if role == auth.RoleReadonly && !readonlyRequestAllowed(r) {
				auditRoleForbidden(auditor, clientIP, r, keyID, role)
				if reg != nil {
					reg.IncRequest(r.Method, http.StatusForbidden)
				}
				writeRoleForbidden(w, role)
				return
			}
			r = r.WithContext(context.WithValue(context.WithValue(r.Context(), verifiedKeyIDContextKey{}, keyID), verifiedRoleContextKey{}, role))
			rw := &statusRecorder{ResponseWriter: w, code: http.StatusOK}
			if reg != nil {
				reg.IncInFlight()
				defer reg.DecInFlight()
			}
			serveRecorded(next, rw, r, func() {
				auditor.APIRequest(clientIP, r.Method, r.URL.Path, audit.OutcomeAllowed, rw.code, ms(start), audit.WithCaller(keyID, role))
				if reg != nil {
					reg.IncRequest(r.Method, rw.code)
					reg.ObserveRequestDuration(time.Since(start).Seconds())
				}
			})
			return
		}

		// Fall through to token verifier.
		if verifier == nil {
			// Ed25519 was configured but request had no signature, and there
			// is no token verifier — authentication required but none presented.
			rejectNoCredentials(w, r, rl, clientIP, auditor, reg)
			return
		}

		provided := agentToken(r)
		// An empty credential is never a candidate. A TOKEN_HASH built from
		// the empty string would otherwise match a request that presents
		// nothing, and the check has to come before any derivation.
		if provided == "" {
			rejectNoCredentials(w, r, rl, clientIP, auditor, reg)
			return
		}
		// Credentials are verified before the lockout so a valid caller behind
		// a shared address is not refused out of hand. That order must not let
		// a locked-out source keep triggering cold Argon2 derivations, which
		// hold the agent-wide slots and starve other sources. So a locked-out
		// source is only verified when the check is cheap (a raw compare, or
		// a TOKEN_HASH whose derivation is already cached) and its window's
		// bounded allowance of such comparisons is unspent, or when it spends
		// the one cold recovery comparison its failure window allows.
		cold, isCold := verifier.(coldTokenVerifier)
		// A verifier with a cheap credential (the metrics scrape secret) has it
		// compared first, always. That comparison is a constant-time digest
		// compare of a high-entropy file secret, so it needs no allowance, and
		// a valid scrape never reaches the cold recovery. A value that doesn't
		// match falls through to the control verifier under the ordinary rules.
		cheapValid := false
		if cheap, ok := verifier.(cheapCredentialVerifier); ok {
			cheapValid = cheap.verifyCheap(provided)
		}
		lockedOutCold := func() bool {
			return isCold && cold.wouldDerive() && rl.lockedOut(clientIP)
		}
		if !cheapValid && lockedOutCold() && !rl.recoveryAvailable(clientIP) {
			rejectLockedOut(w, r, clientIP, auditor, reg)
			return
		}
		releasePreAuth, admitted := rl.admitPreAuth(w, r, clientIP, auditor, reg)
		if !admitted {
			return
		}
		var lockedCmp lockedComparison
		var valid, attempted bool
		var recoveryWindow time.Time
		recovering := false
		if cheapValid {
			valid, attempted = true, true
		} else {
			// Admission can wait for seconds behind the source's other
			// requests, and those can push it into lockout or spend its
			// recovery meanwhile. Without this recheck every queued request
			// would still run a cold derivation. The reservation is atomic, so
			// of several requests competing for one opportunity exactly one
			// proceeds. The one cold recovery is its own allowance, apart from
			// the comparisons.
			if lockedOutCold() {
				var ok bool
				if recoveryWindow, ok = rl.reserveRecovery(clientIP); !ok {
					releasePreAuth()
					rejectLockedOut(w, r, clientIP, auditor, reg)
					return
				}
				recovering = true
			}
			if !recovering {
				// A locked-out source's raw or cached comparisons are bounded:
				// each draws from the source's post-lockout allowance before it
				// runs, so a spent source is refused without comparing anything.
				var cmpOK bool
				lockedCmp, cmpOK = rl.reserveLockedComparison(clientIP)
				if !cmpOK {
					releasePreAuth()
					rejectLockedOut(w, r, clientIP, auditor, reg)
					return
				}
			}
			if recovering {
				valid, attempted = cold.verifyRecovery(provided)
			} else {
				valid, attempted = verifyTokenWithCapacity(verifier, provided)
			}
		}
		releasePreAuth()
		if valid || !attempted {
			rl.releaseLockedComparison(lockedCmp)
		}
		if !attempted {
			// The agent-wide cold Argon2 slots are full. That is the agent's
			// own capacity limit, not a credential verdict, so it doesn't
			// touch the source's failure budget or spend its recovery.
			if recovering {
				rl.releaseRecovery(clientIP, recoveryWindow)
			}
			auditor.RateLimited(clientIP, r.Method, r.URL.Path)
			if reg != nil {
				reg.IncRequest(r.Method, http.StatusTooManyRequests)
				reg.IncRateLimited()
			}
			rejectUnadmitted(w, r, "authentication verification capacity exceeded", http.StatusTooManyRequests)
			return
		}
		if recovering && !valid {
			// A failed recovery comparison keeps the opportunity spent and
			// leaves the window alone: the source is already at its limit, so
			// the failure isn't counted again.
			rejectLockedOut(w, r, clientIP, auditor, reg)
			return
		}

		if !valid {
			if rl.recordAuthFailure(clientIP) {
				rejectLockedOut(w, r, clientIP, auditor, reg)
				return
			}
			slog.Warn("authentication failed", "ip", applog.Sanitize(clientIP))
			auditor.AuthFailure(clientIP, r.Method, r.URL.Path)
			if reg != nil {
				reg.IncRequest(r.Method, http.StatusUnauthorized)
				reg.IncAuthFailure("bad_token")
			}
			rejectUnadmitted(w, r, "unauthorized", http.StatusUnauthorized)
			return
		}

		clearPreAuthDeadline(w)
		rw := &statusRecorder{ResponseWriter: w, code: http.StatusOK}
		if reg != nil {
			reg.IncInFlight()
			defer reg.DecInFlight()
		}
		// A request that authenticated only with the read-only metrics
		// credential is budgeted in the audit ring like a pre-auth denial, so a
		// scrape flood can't displace control records. The sink and the
		// counters see it as before.
		var auditOpts []audit.Option
		if cheapValid {
			auditOpts = append(auditOpts, audit.WithBudgeted())
		}
		serveRecorded(next, rw, r, func() {
			auditor.APIRequest(clientIP, r.Method, r.URL.Path, audit.OutcomeAllowed, rw.code, ms(start), auditOpts...)
			if reg != nil {
				reg.IncRequest(r.Method, rw.code)
				reg.ObserveRequestDuration(time.Since(start).Seconds())
			}
		})
	})
}

// serveRecorded runs next and then finish, which records the audit entry and
// metrics from the status the recorder captured. A handler that aborts a
// response after committing its status panics with http.ErrAbortHandler so the
// client sees the truncation; finish still runs for that sentinel so the
// request is recorded once with the committed status, and the panic continues.
// Any other panic skips finish: the status recorder still reads 200 there, and
// RecoveryMiddleware turns it into a 500 that must not be logged as allowed.
func serveRecorded(next http.Handler, rw http.ResponseWriter, r *http.Request, finish func()) {
	defer func() {
		if rec := recover(); rec != nil {
			// net/http compares the sentinel by identity, so a wrapped one is a real panic.
			if err, ok := rec.(error); ok && err == http.ErrAbortHandler { //nolint:errorlint // net/http recognizes only the exact abort sentinel.
				finish()
			}
			panic(rec)
		}
	}()
	next.ServeHTTP(rw, r)
	finish()
}

// rejectLockedOut answers a request whose credentials failed from a source
// that is already locked out (or can't be tracked) with the 429 path.
func rejectLockedOut(w http.ResponseWriter, r *http.Request, clientIP string, auditor *audit.Logger, reg *metrics.Registry) {
	auditor.RateLimited(clientIP, r.Method, r.URL.Path)
	if reg != nil {
		reg.IncRequest(r.Method, http.StatusTooManyRequests)
		reg.IncRateLimited()
	}
	rejectUnadmitted(w, r, "too many failed attempts", http.StatusTooManyRequests)
}

// statusRecorder wraps ResponseWriter to capture the status code. It must
// forward Flush and Hijack so SSE streaming and Docker exec/attach hijacking
// keep working through the middleware chain.
type statusRecorder struct {
	http.ResponseWriter
	code int
}

func (sr *statusRecorder) WriteHeader(code int) {
	sr.code = code
	sr.ResponseWriter.WriteHeader(code)
}

func (sr *statusRecorder) Flush() {
	if f, ok := sr.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

// FlushError reports a failed flush. http.ResponseController prefers it to
// Flush, which has no return value, so without it a stream handler that checks
// the flush (SSE does, before counting an event as delivered) would always see
// success through this wrapper.
func (sr *statusRecorder) FlushError() error {
	return http.NewResponseController(sr.ResponseWriter).Flush()
}

func (sr *statusRecorder) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	if hj, ok := sr.ResponseWriter.(http.Hijacker); ok {
		return hj.Hijack()
	}
	return nil, nil, http.ErrNotSupported
}

// Unwrap supports http.ResponseController.
func (sr *statusRecorder) Unwrap() http.ResponseWriter {
	return sr.ResponseWriter
}

// ms returns elapsed milliseconds since start as a float64.
func ms(start time.Time) float64 {
	return float64(time.Since(start).Nanoseconds()) / 1e6
}

// RecoveryMiddleware catches panics in downstream handlers, logs the stack
// trace, and returns a 500 Internal Server Error.
func RecoveryMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() {
			if err := recover(); err != nil {
				if err == http.ErrAbortHandler { //nolint:errorlint // net/http recognizes only the exact abort sentinel.
					panic(err)
				}
				stack := debug.Stack()
				slog.Error("panic recovered",
					"error", applog.Sanitize(fmt.Sprintf("%v", err)),
					"stack", string(stack),
					"method", applog.Sanitize(r.Method),
					"path", applog.Sanitize(r.URL.Path),
				)
				http.Error(w, "internal server error", http.StatusInternalServerError)
			}
		}()
		next.ServeHTTP(w, r)
	})
}

// bearerToken extracts a token from the Authorization header if it uses the
// Bearer scheme.
func bearerToken(r *http.Request) string {
	auth := r.Header.Get("Authorization")
	if len(auth) > 7 && strings.EqualFold(auth[:7], "Bearer ") {
		return strings.TrimSpace(auth[7:])
	}
	return ""
}

func agentToken(r *http.Request) string {
	if token := bearerToken(r); token != "" {
		return token
	}
	if token := r.Header.Get(headerPortwingToken); token != "" {
		return token
	}
	return r.Header.Get(headerDrydockAgentSecret)
}

func setAuthReason(h http.Header, reason string) {
	h.Set(auth.HeaderReason, reason)
}

// SetTrustedProxies configures the CIDR ranges whose forwarding headers are
// trusted when extracting the client IP. It must be called before the server
// starts handling requests. With no trusted proxies (the default),
// X-Forwarded-For and X-Real-IP are ignored so spoofed headers cannot evade
// rate limiting.
func (rl *RateLimiter) SetTrustedProxies(nets []*net.IPNet) {
	rl.trustedProxies = nets
}

// ParseTrustedProxies parses CIDR strings into networks for
// SetTrustedProxies. Bare IPs are treated as /32 (or /128 for IPv6).
func ParseTrustedProxies(entries []string) ([]*net.IPNet, error) {
	nets := make([]*net.IPNet, 0, len(entries))
	for _, e := range entries {
		s := strings.TrimSpace(e)
		if s == "" {
			continue
		}
		if !strings.Contains(s, "/") {
			if ip := net.ParseIP(s); ip != nil {
				if ip.To4() != nil {
					s = ip.String() + "/32"
				} else {
					s += "/128"
				}
			}
		}
		_, n, err := net.ParseCIDR(s)
		if err != nil {
			return nil, fmt.Errorf("invalid trusted proxy %q: %w", e, err)
		}
		nets = append(nets, n)
	}
	return nets, nil
}

// clientIP extracts the client IP for rate-limiting purposes. Forwarding
// headers are only consulted when the direct peer is a trusted proxy.
//
// Every X-Forwarded-For field line is merged in order (a proxy such as HAProxy
// with `option forwardfor` appends a separate line rather than extending the
// first), and the combined chain is walked right to left. Each hop may be a
// bare address or an ip:port / [v6]:port pair. A trusted-proxy hop continues
// the walk and the first non-trusted hop wins. A hop that does not parse is a
// boundary: the walk stops there and the direct peer is returned, because
// anything to its left was written by a party we can't vouch for. X-Real-IP is
// consulted only when the chain yields nothing (header absent or every hop a
// trusted proxy), never after an unparseable boundary.
//
// Every value taken from a forwarding header must parse as an IP address. The
// return value keys the auth rate limiter and lands in audit records as the
// actor, so accepting an arbitrary header string would let a caller behind a
// trusted proxy mint a fresh limiter bucket per request, defeating the
// failed-attempt throttle it is supposed to enforce, and write arbitrary
// actor values into the audit trail. Returned addresses are canonicalized
// (IPv4-mapped IPv6 unmapped, zone dropped) so one client keeps one bucket.
func (rl *RateLimiter) clientIP(r *http.Request) string {
	remote := r.RemoteAddr
	if host, _, err := net.SplitHostPort(remote); err == nil {
		remote = host
	}

	remoteIP := net.ParseIP(remote)
	if remoteIP == nil || !ipInNets(remoteIP, rl.trustedProxies) {
		return remote
	}

	// Any X-Forwarded-For field line, even an empty one, makes the chain
	// authoritative: an empty hop is unparseable and ends the walk.
	if xffLines := r.Header.Values("X-Forwarded-For"); len(xffLines) > 0 {
		hops := strings.Split(strings.Join(xffLines, ","), ",")
		for i := len(hops) - 1; i >= 0; i-- {
			addr, ok := parseForwardedHop(hops[i])
			if !ok {
				return remote
			}
			if !ipInNets(net.IP(addr.AsSlice()), rl.trustedProxies) {
				return addr.String()
			}
		}
	}

	if xri := strings.TrimSpace(r.Header.Get("X-Real-IP")); xri != "" {
		if addr, ok := parseForwardedHop(xri); ok && !ipInNets(net.IP(addr.AsSlice()), rl.trustedProxies) {
			return addr.String()
		}
	}

	return remote
}

// parseForwardedHop parses one forwarding-header value as a bare address or an
// ip:port pair and returns it canonicalized: IPv4-mapped IPv6 unmapped and any
// zone dropped.
func parseForwardedHop(hop string) (netip.Addr, bool) {
	hop = strings.TrimSpace(hop)
	addr, err := netip.ParseAddr(hop)
	if err != nil {
		ap, apErr := netip.ParseAddrPort(hop)
		if apErr != nil {
			return netip.Addr{}, false
		}
		addr = ap.Addr()
	}
	return addr.WithZone("").Unmap(), true
}

func ipInNets(ip net.IP, nets []*net.IPNet) bool {
	for _, n := range nets {
		if n.Contains(ip) {
			return true
		}
	}
	return false
}
