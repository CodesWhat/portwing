// SPDX-License-Identifier: MIT

package auth

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"os"
	"path/filepath"
	"sync"
	"syscall"
	"time"

	applog "github.com/codeswhat/portwing/internal/log"
)

// ReplayMarksFileName is the file under the state directory that records, per
// key ID, the highest signed timestamp this agent has accepted.
const ReplayMarksFileName = "replay-marks.json"

const (
	maxReplayMarksBytes = 1024 * 1024
	// replayMarksPruneSpan is the least span, in seconds, below the highest
	// mark that an entry is kept when a snapshot is built. A wider skew window
	// widens it, see pruneSpan. It is relative to the map, never to a clock, so
	// a wrong agent clock cannot prune a live mark.
	replayMarksPruneSpan = 86400
	// replayMarksRetryAfter is how long a failed write holds off further
	// synchronous writes.
	replayMarksRetryAfter = 30 * time.Second
	// replayMarksSyncLead is how far past an accepted forward-dated timestamp a
	// synchronous write persists the mark, in seconds. A controller whose clock
	// runs ahead sends a new future timestamp every second, and an exact mark
	// would cost an fsync for each. Padding the mark covers the next stretch of
	// timestamps, so it costs at most one write per lead interval. The trade is
	// that after a crash the controller's requests dated at or below the padded
	// mark are refused for up to that long. That only errs toward refusing a
	// replay, and the controller recovers by signing a later timestamp. The
	// padded mark is capped at the agent clock plus the skew window, so the
	// startup check never discards it as too far ahead.
	replayMarksSyncLead = 10
)

type replayMarksFile struct {
	Version int              `json:"version"`
	Window  int64            `json:"window"`
	Marks   map[string]int64 `json:"marks"`
}

// replayMarks persists the high-water mark of accepted signed timestamps per
// key, so a request captured before a restart cannot verify again after it.
//
// The nonce cache is per process and the startup floor only refuses timestamps
// older than the start. A request dated ahead of the agent clock (up to the
// skew window) stays admissible past the floor, and its nonce is unknown to the
// next process. The marks close that: the next process refuses any timestamp at
// or below what the previous process accepted from the same key. The refusal
// is keyed to the key's own history, never to time since start, so a fresh
// request verifies at once after a restart.
//
// A mark lives in the signing controller's clock domain, which is why it is
// kept per key and compared with the signed timestamp, not with the agent's
// clock.
type replayMarks struct {
	path string
	// window is the largest skew window, in seconds, of any writer of the
	// retained marks: the larger of this cache's own and the one read from the
	// file. It is written back so the next loader never has to infer what this
	// process accepted from its own, possibly reduced, configuration.
	window int64
	// prior is what the previous process accepted. It is immutable after
	// enable, and it is the only thing refuses enforces.
	prior    map[string]int64
	readOnly bool

	mu      sync.Mutex // guards cur, durable and retryAt; never held during I/O
	cur     map[string]int64
	durable map[string]int64
	retryAt time.Time

	wmu sync.Mutex // serializes file writes; lock order is wmu then mu

	refuseOnce sync.Once
}

// EnableReplayMarks loads the marks file in dir and starts recording marks. Call
// it once, before the cache serves requests.
//
// It never fails startup and never creates dir. It returns an error whenever the
// marks are not fully active, and the caller logs that once:
//   - dir is empty, missing or not a directory: nothing is installed and the
//     startup floor alone applies.
//   - dir cannot hold state (read-only, world-writable): marks from a readable
//     file are still enforced, but none are recorded.
//
// A file that is unreadable, symlinked, foreign-owned, oversized or invalid is
// ignored with a warning, and the next write replaces it.
func (l *NonceLRU) EnableReplayMarks(dir string) error {
	if dir == "" {
		return errors.New("replay marks need a state directory")
	}
	info, err := os.Stat(dir)
	if err != nil {
		return fmt.Errorf("replay marks state directory: %w", err)
	}
	if !info.IsDir() {
		return fmt.Errorf("replay marks state directory %q is not a directory", dir)
	}

	own := int64(l.ttl / 2 / time.Second)
	m := &replayMarks{
		path:   filepath.Join(dir, ReplayMarksFileName),
		window: own,
		prior:  make(map[string]int64),
	}
	if file, ok := loadReplayMarks(m.path); ok {
		if file.Window > m.window {
			m.window = file.Window
		}
		ceiling := int64(0)
		if !l.started.IsZero() {
			// A legitimate mark cannot sit further ahead of the start than the
			// widest skew window of its writer, unless the agent clock moved
			// backwards or the file was forged.
			// A window read from the file can be as large as MaxInt64, so the
			// sum saturates: a wrapped ceiling would be negative and drop
			// every mark, which loosens replay protection.
			if start := l.started.Unix(); m.window > math.MaxInt64-start {
				ceiling = math.MaxInt64
			} else {
				ceiling = start + m.window
			}
		}
		var dropped int
		for id, ts := range file.Marks {
			if ceiling != 0 && ts > ceiling {
				dropped++
				continue
			}
			m.prior[id] = ts
		}
		if dropped > 0 {
			slog.Warn("ignoring replay marks further ahead than the skew window allows; the agent clock may have moved backwards",
				"path", m.path, "ignored", dropped)
		}
	}
	m.cur = copyMarks(m.prior)
	m.durable = copyMarks(m.prior)

	writableErr := CheckStateWritable(dir)
	if writableErr != nil {
		m.readOnly = true
	}
	l.marks = m
	if writableErr != nil {
		return fmt.Errorf("replay marks are read-only: %w", writableErr)
	}
	return nil
}

// FlushReplayMarks persists every mark the running process has recorded. It
// returns nil when marks are off or nothing changed. It ignores the write
// backoff, so a graceful shutdown always tries. Close does not flush.
func (l *NonceLRU) FlushReplayMarks() error {
	return l.marks.flush()
}

func loadReplayMarks(path string) (replayMarksFile, bool) {
	f, err := openManagedStateFile(path, "replay marks file")
	if err != nil {
		if _, statErr := os.Lstat(path); errors.Is(statErr, os.ErrNotExist) || errors.Is(statErr, syscall.ENOTDIR) {
			return replayMarksFile{}, false
		}
		slog.Warn("ignoring replay marks file", "path", path, "error", err)
		return replayMarksFile{}, false
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, maxReplayMarksBytes+1))
	if err == nil && len(data) > maxReplayMarksBytes {
		err = fmt.Errorf("exceeds %d bytes", maxReplayMarksBytes)
	}
	if err != nil {
		slog.Warn("ignoring replay marks file", "path", path, "error", err)
		return replayMarksFile{}, false
	}
	var file replayMarksFile
	if err := json.Unmarshal(data, &file); err != nil {
		slog.Warn("ignoring replay marks file", "path", path, "error", err)
		return replayMarksFile{}, false
	}
	if file.Version != 1 || file.Window < 1 {
		slog.Warn("ignoring replay marks file", "path", path, "error", errors.New("unsupported version or window"))
		return replayMarksFile{}, false
	}
	for id, ts := range file.Marks {
		if !ValidKeyID(id) || ts <= 0 {
			slog.Warn("ignoring replay marks file", "path", path, "error", fmt.Errorf("invalid entry %q", applog.Sanitize(id)))
			return replayMarksFile{}, false
		}
	}
	return file, true
}

func copyMarks(src map[string]int64) map[string]int64 {
	dst := make(map[string]int64, len(src))
	for k, v := range src {
		dst[k] = v
	}
	return dst
}

// refuses reports whether a signed timestamp is at or below the highest one the
// previous process accepted from key. Marks recorded by the running process are
// never enforced: the nonce cache covers in-process replay, and concurrent
// requests legitimately arrive a second lower.
func (m *replayMarks) refuses(key string, ts int64) bool {
	if m == nil {
		return false
	}
	p, ok := m.prior[key]
	if !ok || ts > p {
		return false
	}
	m.refuseOnce.Do(func() {
		slog.Warn("refused a signed request at or below the previous process's high-water mark: a replay, or the controller's clock moved backwards",
			"key_id", applog.Sanitize(key))
	})
	return true
}

// record notes an accepted signed timestamp. A timestamp ahead of the agent's
// current second and above what is durable is written before record returns,
// because the startup floor cannot cover it after a crash. The mark written is
// padded by replayMarksSyncLead, capped at nowUnix plus the skew window, so the
// timestamps that follow are already covered. Everything else
// waits for the shutdown flush.
//
// Crash protection holds only while that write succeeds. When it fails, record
// logs a warning, still lets the request stand, and skips further synchronous
// writes for replayMarksRetryAfter; a crash in that interval can lose the mark.
func (m *replayMarks) record(key string, ts, nowUnix int64) {
	if m == nil {
		return
	}
	m.mu.Lock()
	if ts > m.cur[key] {
		m.cur[key] = ts
	}
	needSync := !m.readOnly && ts > nowUnix && ts > m.durable[key]
	m.mu.Unlock()
	if !needSync {
		return
	}

	m.wmu.Lock()
	defer m.wmu.Unlock()
	m.mu.Lock()
	if ts <= m.durable[key] || time.Now().Before(m.retryAt) {
		m.mu.Unlock()
		return
	}
	snap := m.snapshotLocked()
	// Keep padding other keys have not consumed yet, so this write does not
	// drop their crash protection.
	for k, d := range m.durable {
		if v, ok := snap[k]; ok && d > v {
			snap[k] = d
		}
	}
	if padded := min(ts+replayMarksSyncLead, nowUnix+m.window); padded > snap[key] {
		snap[key] = padded
	}
	m.mu.Unlock()

	err := m.write(snap)
	m.mu.Lock()
	if err == nil {
		m.durable = snap
	} else {
		m.retryAt = time.Now().Add(replayMarksRetryAfter)
	}
	m.mu.Unlock()
	if err != nil {
		slog.Warn("could not persist replay marks; accepting the request and retrying later",
			"path", m.path, "error", err, "retry_after_seconds", int(replayMarksRetryAfter/time.Second))
	}
}

func (m *replayMarks) flush() error {
	if m == nil || m.readOnly {
		return nil
	}
	m.wmu.Lock()
	defer m.wmu.Unlock()
	m.mu.Lock()
	snap := m.snapshotLocked()
	dirty := false
	// A clean shutdown has seen every request, so it writes exact marks, even
	// when that lowers a mark a crash-protection write padded.
	for k, v := range snap {
		if v != m.durable[k] {
			dirty = true
			break
		}
	}
	m.mu.Unlock()
	if !dirty {
		return nil
	}
	if err := m.write(snap); err != nil {
		return fmt.Errorf("persisting replay marks: %w", err)
	}
	m.mu.Lock()
	m.durable = snap
	m.retryAt = time.Time{}
	m.mu.Unlock()
	return nil
}

// pruneSpan is how far below the highest mark an entry can sit and still be
// needed. A mark protects timestamps at or below it, and those pass the clock
// window only while they are within the skew window of the agent's clock. The
// highest mark was accepted no earlier than one window before its timestamp, so
// anything more than two windows below it has aged out for every key. The span
// is never less than replayMarksPruneSpan, and it saturates for a window read
// from a file.
func (m *replayMarks) pruneSpan() int64 {
	if m.window > math.MaxInt64/2 {
		return math.MaxInt64
	}
	return max(replayMarksPruneSpan, 2*m.window)
}

// snapshotLocked copies cur without entries more than pruneSpan below the
// highest. The caller holds mu.
func (m *replayMarks) snapshotLocked() map[string]int64 {
	var top int64
	for _, v := range m.cur {
		if v > top {
			top = v
		}
	}
	span := m.pruneSpan()
	snap := make(map[string]int64, len(m.cur))
	for k, v := range m.cur {
		if v >= top-span {
			snap[k] = v
		}
	}
	return snap
}

func (m *replayMarks) write(snap map[string]int64) error {
	// A struct of ints and a map[string]int64 always encodes.
	data, _ := json.Marshal(replayMarksFile{Version: 1, Window: m.window, Marks: snap})
	return WriteStateFile(m.path, data)
}
