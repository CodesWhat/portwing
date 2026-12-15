// SPDX-License-Identifier: MIT

// Package audit provides structured JSON audit logging for security-relevant
// events. It is intentionally separate from the operational log stream so audit
// records can be routed to a dedicated sink (file, stdout, stderr) without
// mingling with debug/info noise.
//
// # Event schema (stable)
//
// Every audit record is a JSON object on a single line with at minimum:
//
//	{
//	  "ts":          "2006-01-02T15:04:05.999Z07:00",  // RFC 3339 nanosecond
//	  "event":       "<event_type>",                   // see Event* constants
//	  "actor":       "<client IP or edge peer URL>",
//	  "method":      "<HTTP method or message type>",
//	  "path":        "<HTTP path or message path>",
//	  "outcome":     "allowed | denied | error",
//	  "status":      123,                              // HTTP status where applicable (omitted if 0)
//	  "duration_ms": 1.23                              // optional, where measured
//	}
//
// Compose events add:
//
//	"operation": "<up|down|pull|...>",
//	"stack":     "<stack name>"
//
// Exec tunnel events add:
//
//	"container": "<exec path or container ID>",
//	"exec_id":   "<exec resource ID>"
//
// An exec_start record is written for each attempt that reaches the admission
// decision, before anything is forwarded to the Docker daemon. Its outcome is
// "allowed" when the exec was admitted and "denied" when it was refused: by an
// exec session or request limit, or on the typed edge path by a missing or
// duplicate exec ID. A streamed-body start dropped while its body was still
// being reassembled never reaches the decision and writes no record.
//
// Enrollment events add:
//
//	"key_id": "<enrolled key ID on allowed results; empty on denied results>"
//
// api_request, compose_op and exec_start records add "key_id" when the caller
// authenticated with an Ed25519 key (the verified key on the Standard path, the
// session signing key on the Edge path); it is omitted for shared-token and
// unauthenticated callers.
//
// # Configuration
//
// Set AUDIT_LOG to one of:
//
//	""        – auditing disabled (default); zero overhead beyond a nil check
//	"stdout"  – write to os.Stdout
//	"stderr"  – write to os.Stderr
//	"<path>"  – write to a file; opened append-only, mode 0600
//
// Set AUDIT_BUFFER_SIZE to the number of recent audit records to keep in
// memory for pull-based export via GET /_portwing/audit. Default 256; 0
// disables the buffer. The buffer is independent of AUDIT_LOG — it works even
// when slog output is disabled.
//
// Caller-supplied string fields are bounded before a record is built, so the
// sink, the buffer and the export carry the same value: free-form fields (path,
// container, stack, stack_dir, reason) are cut to 4096 bytes, and the others to
// 32 to 256. A cut field ends in "[truncated]", counts the marker toward its
// limit, and is never cut inside a UTF-8 sequence.
//
// The buffer coalesces and budgets pre-auth denials (auth_failure, rate_limited
// and denied api_request records with no key_id) so a flood can't push out
// privileged records. Identical denials within 10 seconds fold into one record
// whose "count" field says how many it stands for (omitted means 1), and
// pre-auth records never hold more than a quarter of the buffer. The AUDIT_LOG
// sink still gets one line per denial.
package audit

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"io"
	"log/slog"
	"os"
	"time"

	applog "github.com/codeswhat/portwing/internal/log"
)

// Event type constants — stable identifiers used in the "event" field.
const (
	EventAPIRequest  = "api_request"  // any authenticated HTTP request
	EventExecStart   = "exec_start"   // exec tunnel started
	EventComposeOp   = "compose_op"   // Docker Compose operation
	EventAuthFailure = "auth_failure" // invalid token presented
	EventRateLimited = "rate_limited" // request blocked by rate limiter
	EventEnrollment  = "enrollment"   // Ed25519 enrollment result via /api/portwing/enroll
	EventKeyRotation = "key_rotation"
	// EventTLSReload records a SIGHUP reload of the listener certificate and
	// client CA bundle, successful or refused.
	EventTLSReload = "tls_reload"
	// EventSignatureLock records a key being locked to signature version 3
	// ("lock") or an operator clearing that lock ("clear", "clear_all").
	EventSignatureLock = "signature_lock"
)

// Outcome values for the "outcome" field.
const (
	OutcomeAllowed = "allowed"
	OutcomeDenied  = "denied"
	OutcomeError   = "error"
	// OutcomeCancelled marks an operation whose request ended before it
	// finished, such as a compose deploy stopped by a client disconnect.
	OutcomeCancelled = "cancelled"
)

// ReasonCapabilityDisabled is the reason on a record for a request refused
// because DISABLE_EXEC or DISABLE_COMPOSE switched that capability off.
const ReasonCapabilityDisabled = "capability_disabled"

// ReasonUnsupportedAPI is the reason on a record for a request refused because
// it addresses an API the proxy doesn't serve, such as Podman's native libpod
// routes.
const ReasonUnsupportedAPI = "unsupported_api"

// ReasonRoleForbidden is the reason on a record for a request refused because
// the Ed25519 key that signed it has a role that doesn't allow the route.
const ReasonRoleForbidden = "role_forbidden"

// ReasonLabelMode is the reason on a record for a compose operation that ran by
// project label only because the input guard refused the stack's files.
const ReasonLabelMode = "label_mode"

// Option adjusts an audit record before it is written.
type Option func(*options)

type options struct {
	keyID, reason string
	role          string
	stackDir      string
	budgeted      bool
}

// resolveOptions applies opts to a fresh options value and bounds its
// caller-supplied strings, so every record built from it carries the same value
// in the sink and the ring. With no opts it returns
// the zero value before declaring the working copy: handing &o to an opaque func
// makes o escape, so declaring it first would heap-allocate on every call.
func resolveOptions(opts []Option) options {
	if len(opts) == 0 {
		return options{}
	}
	var o options
	for _, f := range opts {
		f(&o)
	}
	// Most records set one or two of these, and an empty field has nothing to
	// bound, so it skips the call.
	if o.keyID != "" {
		o.keyID = boundField(o.keyID, maxIDBytes)
	}
	if o.role != "" {
		o.role = boundField(o.role, maxRoleBytes)
	}
	if o.reason != "" {
		o.reason = boundField(o.reason, maxTextBytes)
	}
	if o.stackDir != "" {
		o.stackDir = boundField(o.stackDir, maxTextBytes)
	}
	return o
}

// WithReason records why an operation ended early, such as the reason a
// controller gave when it cancelled an in-flight request. An empty reason
// leaves the field out.
func WithReason(reason string) Option { return func(o *options) { o.reason = reason } }

// reasonOf returns the reason set by WithReason, or "".
func reasonOf(opts []Option) string { return resolveOptions(opts).reason }

// reasonAttr appends the reason attribute to attrs when reason is set.
func reasonAttr(reason string, attrs []slog.Attr) []slog.Attr {
	if reason != "" {
		attrs = append(attrs, slog.String("reason", applog.Sanitize(reason)))
	}
	return attrs
}

// WithStackDir records the stack directory a compose operation targeted.
func WithStackDir(dir string) Option { return func(o *options) { o.stackDir = dir } }

// stackDirAttr appends the stack_dir attribute to attrs when dir is set.
func stackDirAttr(dir string, attrs []slog.Attr) []slog.Attr {
	if dir != "" {
		attrs = append(attrs, slog.String("stack_dir", applog.Sanitize(dir)))
	}
	return attrs
}

// WithBudgeted marks a record for the ring's pre-auth budget and coalescing
// even though it is not a denial, for a request that authenticated only with
// the read-only metrics credential. The sink and the counters are unchanged.
func WithBudgeted() Option { return func(o *options) { o.budgeted = true } }

// budgetedOf reports whether WithBudgeted was set.
func budgetedOf(opts []Option) bool { return resolveOptions(opts).budgeted }

// WithKeyID attributes a record to the Ed25519 key that authenticated the
// caller. An empty id leaves the record unattributed.
func WithKeyID(id string) Option { return func(o *options) { o.keyID = id } }

// WithCaller attributes a record to the Ed25519 key that authenticated the
// caller and that key's role. Empty values leave their fields out.
func WithCaller(keyID, role string) Option {
	return func(o *options) { o.keyID, o.role = keyID, role }
}

// roleAttr appends the role attribute to attrs when role is set.
func roleAttr(role string, attrs []slog.Attr) []slog.Attr {
	if role != "" {
		attrs = append(attrs, slog.String("role", applog.Sanitize(role)))
	}
	return attrs
}

// keyAttr appends the key_id attribute to attrs when keyID is set.
func keyAttr(keyID string, attrs []slog.Attr) []slog.Attr {
	if keyID != "" {
		attrs = append(attrs, slog.String("key_id", applog.Sanitize(keyID)))
	}
	return attrs
}

func keyIDOf(opts []Option) string { return resolveOptions(opts).keyID }

// Logger is a structured audit logger. The zero value is valid and emits
// nothing (auditing disabled). All methods are safe for concurrent use.
type Logger struct {
	log    *slog.Logger // nil when slog output is disabled
	ring   *ring        // nil when the in-memory buffer is disabled
	closer func()       // flushes/closes the underlying file; no-op for non-file sinks
	epoch  string       // random per-process generation embedded in export cursors
}

// Stats describes the current audit sink and in-memory export buffer.
type Stats struct {
	Records      int
	Capacity     int
	SinkEnabled  bool
	OldestCursor uint64
	LatestCursor uint64
	// Epoch identifies this Logger's buffer generation. Export cursors carry it
	// so a cursor minted by a previous process is never read as one of ours.
	Epoch string
}

// New creates a Logger that writes to the sink indicated by dest and keeps an
// in-memory ring buffer of the most recent bufferSize events.
// dest == "" disables slog output. bufferSize <= 0 disables the buffer.
// The two are independent: a buffer works even when dest is "".
// The returned closer is retained internally; callers should use Logger.Close()
// on shutdown instead.
func New(dest string, bufferSize int) (*Logger, func(), error) {
	var gen [8]byte
	_, _ = rand.Read(gen[:]) // never returns an error (crypto/rand docs)
	l := &Logger{closer: func() {}, epoch: hex.EncodeToString(gen[:])}
	if bufferSize > 0 {
		l.ring = newRing(bufferSize)
	}
	if dest == "" {
		return l, func() {}, nil
	}

	var w io.Writer

	switch dest {
	case "stdout":
		w = os.Stdout
	case "stderr":
		w = os.Stderr
	default:
		// #nosec G304 -- AUDIT_LOG is an explicit operator-configured destination.
		f, err := os.OpenFile(dest, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
		if err != nil {
			return nil, func() {}, err
		}
		w = f
		l.closer = func() { _ = f.Close() }
	}

	h := slog.NewJSONHandler(w, &slog.HandlerOptions{
		// Include time as the first attribute so audit lines sort naturally.
		ReplaceAttr: func(_ []string, a slog.Attr) slog.Attr {
			if a.Key == slog.TimeKey {
				a.Value = slog.StringValue(a.Value.Time().UTC().Format(time.RFC3339Nano))
			}
			return a
		},
	})

	l.log = slog.New(h)
	return l, l.closer, nil
}

// Close flushes and closes the underlying file sink. It is a no-op for
// stdout, stderr, and disabled loggers, and is safe to call more than once.
func (l *Logger) Close() {
	if l.closer != nil {
		l.closer()
	}
}

// Enabled reports whether slog output is active.
func (l *Logger) Enabled() bool { return l.log != nil }

// Records returns the most recent audit records from the in-memory buffer,
// newest-first, capped at limit. limit <= 0 returns all buffered records.
// Returns an empty slice when the buffer is disabled or empty.
func (l *Logger) Records(limit int) []Record {
	if l.ring == nil {
		return []Record{}
	}
	return l.ring.records(limit)
}

// RecordsAfter returns retained records with a cursor greater than after in
// oldest-first export order, along with the current buffer window. It is the
// export read, so it also raises the ring's export watermark: records it
// returns are never folded into again.
func (l *Logger) RecordsAfter(after uint64, limit int) ([]Record, Stats) {
	return l.recordsAfter(after, limit, false)
}

// RecordsAfterChecked is RecordsAfter for a request that supplied a cursor. The
// watermark is raised only when the cursor is inside the retained window, so a
// read the caller answers with 409 freezes nothing.
func (l *Logger) RecordsAfterChecked(after uint64, limit int) ([]Record, Stats) {
	return l.recordsAfter(after, limit, true)
}

func (l *Logger) recordsAfter(after uint64, limit int, validate bool) ([]Record, Stats) {
	stats := l.Stats()
	if l.ring == nil {
		return []Record{}, stats
	}
	records, oldest, latest := l.ring.exportAfterChecked(after, limit, validate)
	stats.OldestCursor = oldest
	stats.LatestCursor = latest
	return records, stats
}

// Stats returns current audit sink and buffer state.
func (l *Logger) Stats() Stats {
	stats := Stats{SinkEnabled: l.log != nil, Epoch: l.epoch}
	if l.ring == nil {
		return stats
	}
	stats.Records, stats.Capacity, stats.OldestCursor, stats.LatestCursor = l.ring.stats()
	return stats
}

// APIRequest records an authenticated (or rejected) HTTP API call.
func (l *Logger) APIRequest(actor, method, path, outcome string, status int, durationMs float64, opts ...Option) {
	o := resolveOptions(opts)
	keyID, role, reason, budgeted := o.keyID, o.role, o.reason, o.budgeted
	if l.log == nil && l.ring == nil {
		return
	}
	actor, method, path = boundField(actor, maxActorBytes), boundField(method, maxMethodBytes), boundField(path, maxTextBytes)
	if l.log != nil {
		sinkActor, sinkMethod, sinkPath := actor, method, path
		if budgeted || (outcome == OutcomeDenied && keyID == "") {
			sinkActor, sinkMethod, sinkPath = boundPreAuthSink(actor, method, path)
		}
		l.log.LogAttrs(context.Background(), slog.LevelInfo, "", keyAttr(
			keyID, roleAttr(role, reasonAttr(reason, []slog.Attr{
				slog.String("event", EventAPIRequest),
				slog.String("actor", applog.Sanitize(sinkActor)),
				slog.String("method", applog.Sanitize(sinkMethod)),
				slog.String("path", applog.Sanitize(sinkPath)),
				slog.String("outcome", outcome),
				slog.Int("status", status),
				slog.Float64("duration_ms", durationMs),
			})))...)
	}
	if l.ring != nil {
		l.ring.push(Record{
			Time:       time.Now().UTC(),
			Event:      EventAPIRequest,
			Actor:      actor,
			Method:     method,
			Path:       path,
			Outcome:    outcome,
			Status:     status,
			DurationMs: durationMs,
			KeyID:      keyID,
			Role:       role,
			Reason:     reason,
			Budgeted:   budgeted,
		})
	}
}

// boundPreAuthSink applies the ring's retention limits to the fields of a
// pre-auth denial before they reach the sink, so an unauthenticated caller
// can't make each sink line as long as its request line. The limits match
// ring.push, and the cut happens before sanitizing so the work stays bounded.
func boundPreAuthSink(actor, method, path string) (string, string, string) {
	return retainedDisplay(actor, 256), retainedDisplay(method, 64), retainedDisplay(path, 4096)
}

// AuthFailure records a failed authentication attempt.
func (l *Logger) AuthFailure(actor, method, path string) {
	if l.log == nil && l.ring == nil {
		return
	}
	actor, method, path = boundField(actor, maxActorBytes), boundField(method, maxMethodBytes), boundField(path, maxTextBytes)
	if l.log != nil {
		actor, method, path := boundPreAuthSink(actor, method, path)
		l.log.Info("",
			slog.String("event", EventAuthFailure),
			slog.String("actor", applog.Sanitize(actor)),
			slog.String("method", applog.Sanitize(method)),
			slog.String("path", applog.Sanitize(path)),
			slog.String("outcome", OutcomeDenied),
		)
	}
	if l.ring != nil {
		l.ring.push(Record{
			Time:    time.Now().UTC(),
			Event:   EventAuthFailure,
			Actor:   actor,
			Method:  method,
			Path:    path,
			Outcome: OutcomeDenied,
		})
	}
}

// RateLimited records a request blocked by the rate limiter.
func (l *Logger) RateLimited(actor, method, path string) {
	if l.log == nil && l.ring == nil {
		return
	}
	actor, method, path = boundField(actor, maxActorBytes), boundField(method, maxMethodBytes), boundField(path, maxTextBytes)
	if l.log != nil {
		actor, method, path := boundPreAuthSink(actor, method, path)
		l.log.Info("",
			slog.String("event", EventRateLimited),
			slog.String("actor", applog.Sanitize(actor)),
			slog.String("method", applog.Sanitize(method)),
			slog.String("path", applog.Sanitize(path)),
			slog.String("outcome", OutcomeDenied),
		)
	}
	if l.ring != nil {
		l.ring.push(Record{
			Time:    time.Now().UTC(),
			Event:   EventRateLimited,
			Actor:   actor,
			Method:  method,
			Path:    path,
			Outcome: OutcomeDenied,
		})
	}
}

// ComposeOp records a Docker Compose lifecycle operation.
func (l *Logger) ComposeOp(actor, operation, stack, outcome string, opts ...Option) {
	o := resolveOptions(opts)
	keyID, role, reason := o.keyID, o.role, o.reason
	if l.log == nil && l.ring == nil {
		return
	}
	actor, operation, stack = boundField(actor, maxActorBytes), boundField(operation, maxOperationBytes), boundField(stack, maxTextBytes)
	if l.log != nil {
		l.log.LogAttrs(context.Background(), slog.LevelInfo, "", keyAttr(
			keyID, roleAttr(role, reasonAttr(reason, stackDirAttr(o.stackDir, []slog.Attr{
				slog.String("event", EventComposeOp),
				slog.String("actor", applog.Sanitize(actor)),
				slog.String("operation", applog.Sanitize(operation)),
				slog.String("stack", applog.Sanitize(stack)),
				slog.String("outcome", outcome),
			}))))...)
	}
	if l.ring != nil {
		l.ring.push(Record{
			Time:      time.Now().UTC(),
			Event:     EventComposeOp,
			Actor:     actor,
			Operation: operation,
			Stack:     stack,
			StackDir:  o.stackDir,
			Outcome:   outcome,
			KeyID:     keyID,
			Role:      role,
			Reason:    reason,
		})
	}
}

// Enrollment records an Ed25519 key enrollment event.
// outcome is OutcomeAllowed on success, OutcomeDenied on failure.
func (l *Logger) Enrollment(actor, keyID, outcome string) {
	if l.log == nil && l.ring == nil {
		return
	}
	actor, keyID = boundField(actor, maxActorBytes), boundField(keyID, maxIDBytes)
	if l.log != nil {
		l.log.Info("",
			slog.String("event", EventEnrollment),
			slog.String("actor", applog.Sanitize(actor)),
			slog.String("key_id", applog.Sanitize(keyID)),
			slog.String("outcome", outcome),
		)
	}
	if l.ring != nil {
		l.ring.push(Record{
			Time:    time.Now().UTC(),
			Event:   EventEnrollment,
			Actor:   actor,
			KeyID:   keyID,
			Outcome: outcome,
		})
	}
}

func (l *Logger) KeyRotation(actor, operation, keyID, outcome string) {
	actor, operation, keyID = boundField(actor, maxActorBytes), boundField(operation, maxOperationBytes), boundField(keyID, maxIDBytes)
	if l.log != nil {
		l.log.Info("", slog.String("event", EventKeyRotation),
			slog.String("actor", applog.Sanitize(actor)),
			slog.String("operation", applog.Sanitize(operation)),
			slog.String("key_id", applog.Sanitize(keyID)), slog.String("outcome", outcome))
	}
	if l.ring != nil {
		l.ring.push(Record{Time: time.Now().UTC(), Event: EventKeyRotation,
			Actor: actor, Operation: operation, KeyID: keyID, Outcome: outcome})
	}
}

// TLSReload records a SIGHUP reload of the TLS certificate and client CA.
// outcome is OutcomeAllowed when the new material went live and OutcomeError
// when it was refused and the old material kept. reason is empty on success.
func (l *Logger) TLSReload(outcome, reason string) {
	reason = boundField(reason, maxTextBytes)
	if l.log != nil {
		attrs := []any{slog.String("event", EventTLSReload),
			slog.String("actor", "system"),
			slog.String("operation", "sighup"),
			slog.String("outcome", outcome)}
		if reason != "" {
			attrs = append(attrs, slog.String("reason", applog.Sanitize(reason)))
		}
		l.log.Info("", attrs...)
	}
	if l.ring != nil {
		l.ring.push(Record{Time: time.Now().UTC(), Event: EventTLSReload,
			Actor: "system", Operation: "sighup", Outcome: outcome, Reason: reason})
	}
}

// SignatureLock records a downgrade-lock change: operation is "lock" when a key
// first verifies a v3 request, "clear" or "clear_all" when an operator removes
// locks. keyID is empty for "clear_all".
func (l *Logger) SignatureLock(actor, operation, keyID, outcome string) {
	actor, operation, keyID = boundField(actor, maxActorBytes), boundField(operation, maxOperationBytes), boundField(keyID, maxIDBytes)
	if l.log != nil {
		l.log.Info("", slog.String("event", EventSignatureLock),
			slog.String("actor", applog.Sanitize(actor)),
			slog.String("operation", applog.Sanitize(operation)),
			slog.String("key_id", applog.Sanitize(keyID)), slog.String("outcome", outcome))
	}
	if l.ring != nil {
		l.ring.push(Record{Time: time.Now().UTC(), Event: EventSignatureLock,
			Actor: actor, Operation: operation, KeyID: keyID, Outcome: outcome})
	}
}

// ExecOutcome maps an exec admission decision to the outcome an exec_start
// record carries: OutcomeAllowed when a session slot was taken, OutcomeDenied
// when the request was refused.
func ExecOutcome(admitted bool) string {
	if admitted {
		return OutcomeAllowed
	}
	return OutcomeDenied
}

// ExecStart records an exec start attempt at the admission decision, before
// anything reaches the Docker daemon. outcome is OutcomeAllowed when the exec
// was admitted and OutcomeDenied when a limit refused it.
func (l *Logger) ExecStart(actor, container, execID, outcome string, opts ...Option) {
	o := resolveOptions(opts)
	keyID, role, reason := o.keyID, o.role, o.reason
	if l.log == nil && l.ring == nil {
		return
	}
	actor, container, execID = boundField(actor, maxActorBytes), boundField(container, maxTextBytes), boundField(execID, maxIDBytes)
	if l.log != nil {
		l.log.LogAttrs(context.Background(), slog.LevelInfo, "", keyAttr(
			keyID, roleAttr(role, reasonAttr(reason, []slog.Attr{
				slog.String("event", EventExecStart),
				slog.String("actor", applog.Sanitize(actor)),
				slog.String("container", applog.Sanitize(container)),
				slog.String("exec_id", applog.Sanitize(execID)),
				slog.String("outcome", outcome),
			})))...)
	}
	if l.ring != nil {
		l.ring.push(Record{
			Time:      time.Now().UTC(),
			Event:     EventExecStart,
			Actor:     actor,
			Container: container,
			ExecID:    execID,
			Outcome:   outcome,
			KeyID:     keyID,
			Role:      role,
			Reason:    reason,
		})
	}
}
