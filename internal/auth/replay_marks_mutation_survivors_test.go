// SPDX-License-Identifier: MIT

package auth

import (
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const (
	survivorKeyA = "aaaaaaaaaaaaaaaa"
	survivorKeyB = "bbbbbbbbbbbbbbbb"
)

// Marks past the ceiling are dropped and counted. The warning carries the
// count, and no warning is logged when nothing was dropped.
func TestReplayMarks_DroppedMarksWarning(t *testing.T) {
	start := marksBase
	t.Run("one dropped", func(t *testing.T) {
		logs := captureSlog(t)
		dir := t.TempDir()
		writeMarksFile(t, dir, replayMarksFile{Version: 1, Window: marksWindow, Marks: map[string]int64{
			survivorKeyA: start.Unix() + marksWindow,     // at the ceiling, kept
			survivorKeyB: start.Unix() + marksWindow + 1, // one past, dropped
		}})
		c := marksCache(t, dir, start)
		if _, ok := c.marks.prior[survivorKeyA]; !ok {
			t.Fatal("mark at the ceiling was dropped")
		}
		if _, ok := c.marks.prior[survivorKeyB]; ok {
			t.Fatal("mark past the ceiling was kept")
		}
		out := logs()
		if !strings.Contains(out, "ignoring replay marks further ahead") || !strings.Contains(out, "ignored=1") {
			t.Fatalf("missing dropped-marks warning with ignored=1: %q", out)
		}
	})
	t.Run("none dropped", func(t *testing.T) {
		logs := captureSlog(t)
		dir := t.TempDir()
		writeMarksFile(t, dir, replayMarksFile{Version: 1, Window: marksWindow, Marks: map[string]int64{
			survivorKeyA: start.Unix() + marksWindow,
		}})
		marksCache(t, dir, start)
		if out := logs(); strings.Contains(out, "ignoring replay marks further ahead") {
			t.Fatalf("warned although nothing was dropped: %q", out)
		}
	})
}

// A marks file of exactly maxReplayMarksBytes loads; one byte more is refused
// even though it is still valid JSON.
func TestReplayMarks_FileSizeBoundary(t *testing.T) {
	const body = `{"version":1,"window":60,"marks":{"aaaaaaaaaaaaaaaa":1800000005}}`
	for _, tc := range []struct {
		name   string
		size   int
		wantOK bool
	}{
		{"one byte under", maxReplayMarksBytes - 1, true},
		{"exactly the limit", maxReplayMarksBytes, true},
		{"one byte over", maxReplayMarksBytes + 1, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			captureSlog(t)
			dir := t.TempDir()
			path := filepath.Join(dir, ReplayMarksFileName)
			// Leading padding keeps the closing brace at the end, so a read
			// that stops one byte short cannot parse.
			data := strings.Repeat(" ", tc.size-len(body)) + body
			if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
				t.Fatal(err)
			}
			file, ok := loadReplayMarks(path)
			if ok != tc.wantOK {
				t.Fatalf("loadReplayMarks ok = %v, want %v", ok, tc.wantOK)
			}
			if ok && file.Marks[survivorKeyA] != 1800000005 {
				t.Fatalf("marks = %v", file.Marks)
			}
		})
	}
}

// A window of 1 is the smallest valid one; 0 is refused.
func TestReplayMarks_WindowBoundary(t *testing.T) {
	for _, tc := range []struct {
		window int64
		wantOK bool
	}{{0, false}, {1, true}, {2, true}} {
		t.Run(fmt.Sprint(tc.window), func(t *testing.T) {
			captureSlog(t)
			dir := t.TempDir()
			writeMarksFile(t, dir, replayMarksFile{Version: 1, Window: tc.window, Marks: map[string]int64{survivorKeyA: 1800000005}})
			_, ok := loadReplayMarks(filepath.Join(dir, ReplayMarksFileName))
			if ok != tc.wantOK {
				t.Fatalf("window %d: ok = %v, want %v", tc.window, ok, tc.wantOK)
			}
		})
	}
}

// record never creates an entry for a zero timestamp, and writes synchronously
// only for a timestamp strictly ahead of the agent's current second.
func TestReplayMarks_RecordBoundaries(t *testing.T) {
	now := marksBase.Unix()
	for _, tc := range []struct {
		name      string
		ts        int64
		wantWrite bool
	}{
		{"one behind now", now - 1, false},
		{"equal to now", now, false},
		{"one ahead of now", now + 1, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			c := marksCache(t, dir, marksBase)
			c.marks.record(survivorKeyA, tc.ts, now)
			_, err := os.Stat(filepath.Join(dir, ReplayMarksFileName))
			if wrote := err == nil; wrote != tc.wantWrite {
				t.Fatalf("synchronous write = %v, want %v (stat err %v)", wrote, tc.wantWrite, err)
			}
		})
	}
	t.Run("zero timestamp creates no entry", func(t *testing.T) {
		c := marksCache(t, t.TempDir(), marksBase)
		c.marks.record(survivorKeyA, 0, now)
		if _, ok := c.marks.cur[survivorKeyA]; ok {
			t.Fatal("a zero timestamp created a mark")
		}
	})
}

// The persistence warning is logged when the write fails and only then.
func TestReplayMarks_WriteWarningOnlyOnFailure(t *testing.T) {
	now := marksBase.Unix()
	const warning = "could not persist replay marks"
	t.Run("success", func(t *testing.T) {
		logs := captureSlog(t)
		c := marksCache(t, t.TempDir(), marksBase)
		c.marks.record(survivorKeyA, now+5, now)
		if out := logs(); strings.Contains(out, warning) {
			t.Fatalf("warned on a successful write: %q", out)
		}
	})
	t.Run("failure", func(t *testing.T) {
		logs := captureSlog(t)
		c := marksCache(t, t.TempDir(), marksBase)
		blockingCreate(t, func() error { return errors.New("injected disk failure") })
		c.marks.record(survivorKeyA, now+5, now)
		if out := logs(); !strings.Contains(out, warning) {
			t.Fatalf("no warning on a failed write: %q", out)
		}
	})
}

// pruneSpan doubles the window until the doubling would overflow. The window
// at exactly MaxInt64/2 doubles to MaxInt64-1 and does not saturate.
func TestReplayMarks_PruneSpanSaturationEdge(t *testing.T) {
	for _, tc := range []struct {
		window int64
		want   int64
	}{
		{math.MaxInt64/2 - 1, math.MaxInt64 - 3},
		{math.MaxInt64 / 2, math.MaxInt64 - 1},
		{math.MaxInt64/2 + 1, math.MaxInt64},
	} {
		if got := (&replayMarks{window: tc.window}).pruneSpan(); got != tc.want {
			t.Errorf("pruneSpan(window=%d) = %d, want %d", tc.window, got, tc.want)
		}
	}
}

// A marks file that is simply absent (missing, or under a path component that
// is not a directory) is the first-start case and stays silent. A file that
// exists but cannot be used is warned about.
func TestLoadReplayMarks_AbsentFileIsSilent(t *testing.T) {
	const warning = "ignoring replay marks file"
	dir := t.TempDir()
	notDir := filepath.Join(dir, "plain-file")
	if err := os.WriteFile(notDir, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name     string
		path     string
		wantWarn bool
	}{
		{"missing", filepath.Join(dir, "marks.json"), false},
		{"parent is a file", filepath.Join(notDir, "marks.json"), false},
		{"corrupt", notDir, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logs := captureSlog(t)
			if _, ok := loadReplayMarks(tc.path); ok {
				t.Fatal("loaded marks from an unusable path")
			}
			if got := strings.Contains(logs(), warning); got != tc.wantWarn {
				t.Fatalf("warned = %v, want %v: %q", got, tc.wantWarn, logs())
			}
		})
	}
}

// A record that waited on the write lock re-checks the durable mark. When a
// concurrent writer already made this very timestamp durable, it writes
// nothing.
func TestReplayMarks_RecordSkipsWriteWhenDurableEqualsTimestamp(t *testing.T) {
	now := marksBase.Unix()
	ts := now + 5
	dir := t.TempDir()
	c := marksCache(t, dir, marksBase)
	m := c.marks

	m.wmu.Lock() // stand in for the concurrent writer
	done := make(chan struct{})
	go func() {
		defer close(done)
		m.record(survivorKeyA, ts, now)
	}()
	// record sets cur under mu before it queues on wmu; wait for that, then
	// let the "concurrent writer" make ts durable.
	deadline := time.Now().Add(5 * time.Second)
	for {
		m.mu.Lock()
		seen := m.cur[survivorKeyA] == ts
		if seen {
			m.durable[survivorKeyA] = ts
		}
		m.mu.Unlock()
		if seen {
			break
		}
		if time.Now().After(deadline) {
			m.wmu.Unlock()
			t.Fatal("record never reached the write lock")
		}
		time.Sleep(time.Millisecond)
	}
	// Give record time to block on wmu after its first critical section.
	time.Sleep(50 * time.Millisecond)
	m.wmu.Unlock()
	<-done

	if _, err := os.Stat(filepath.Join(dir, ReplayMarksFileName)); err == nil {
		t.Fatal("record wrote the marks file although its timestamp was already durable")
	}
}
