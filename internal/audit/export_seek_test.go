// SPDX-License-Identifier: MIT

package audit

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

// referenceRecordsAfter is the full forward walk the export used before it
// sought from the cursor. It is the oracle for the seeking version.
func referenceRecordsAfter(rb *ring, after uint64, limit int) []Record {
	out := []Record{}
	// rb.size bounds the walk, so a corrupt next link ends it instead of
	// growing out forever.
	for i, slot := 0, rb.first; i < rb.size && slot >= 0; i, slot = i+1, rb.next[slot] {
		if rb.buf[slot].Cursor <= after {
			continue
		}
		out = append(out, rb.buf[slot])
		if limit > 0 && len(out) >= limit {
			break
		}
	}
	return out
}

func TestRecordsAfterMatchesFullWalk(t *testing.T) {
	// A wrapped ring with pre-auth records evicted from the middle leaves
	// gaps in the cursor sequence.
	rb := newRing(64)
	for i := 0; i < 300; i++ {
		at := preAuthTestEpoch.Add(time.Duration(i) * time.Minute)
		if i%3 == 0 {
			rb.push(preAuthDenial(at, fmt.Sprintf("src-%d", i), "/x"))
		} else {
			rb.push(privilegedRecord(at, i))
		}
	}
	oldest := rb.buf[rb.first].Cursor
	latest := rb.nextCur
	if latest-oldest+1 <= uint64(rb.size) {
		t.Fatalf("expected cursor gaps, window %d..%d holds %d", oldest, latest, rb.size)
	}
	for after := uint64(0); after <= latest+3; after++ {
		for _, limit := range []int{0, -1, 1, 2, 7, 64, 500} {
			got, gotOldest, gotLatest := rb.recordsAfterLocked(after, limit)
			want := referenceRecordsAfter(rb, after, limit)
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("after=%d limit=%d: got %d records, want %d", after, limit, len(got), len(want))
			}
			if got == nil {
				t.Fatalf("after=%d limit=%d: nil result", after, limit)
			}
			if gotOldest != oldest || gotLatest != latest {
				t.Fatalf("after=%d limit=%d: window %d..%d, want %d..%d", after, limit, gotOldest, gotLatest, oldest, latest)
			}
			if limit > 0 && cap(got) > limit {
				t.Fatalf("after=%d limit=%d: cap %d exceeds limit", after, limit, cap(got))
			}
		}
	}
}

func TestRecordsAfterEmptyAndPastTip(t *testing.T) {
	rb := newRing(8)
	got, oldest, latest := rb.recordsAfterLocked(5, 10)
	if len(got) != 0 || got == nil || oldest != 0 || latest != 0 {
		t.Fatalf("empty ring: %v %d %d", got, oldest, latest)
	}
	for i := 0; i < 5; i++ {
		rb.push(privilegedRecord(preAuthTestEpoch, i))
	}
	got, oldest, latest = rb.recordsAfterLocked(99, 10)
	if len(got) != 0 || got == nil || oldest != 1 || latest != 5 {
		t.Fatalf("past tip: %v %d %d", got, oldest, latest)
	}
}

func TestExportEpochAndCursorChecksUnchanged(t *testing.T) {
	l, closer, err := New("", 8)
	if err != nil {
		t.Fatal(err)
	}
	defer closer()
	for i := 0; i < 20; i++ {
		l.ComposeOp("a", "up", fmt.Sprintf("s%d", i), OutcomeAllowed)
	}
	recs, st := l.RecordsAfterChecked(st0(l), 3)
	if len(recs) != 3 || recs[0].Cursor != st.OldestCursor {
		t.Fatalf("unexpected page: %d records, oldest %d", len(recs), st.OldestCursor)
	}
	recs, st = l.RecordsAfterChecked(st.LatestCursor-1, 100)
	if len(recs) != 1 || recs[0].Cursor != st.LatestCursor {
		t.Fatalf("tip page: %d records", len(recs))
	}
	// Cursor past the tip delivers nothing and must not move the watermark.
	before := l.ring.exported
	recs, _ = l.RecordsAfterChecked(st.LatestCursor+10, 100)
	if len(recs) != 0 || l.ring.exported != before {
		t.Fatalf("past tip: %d records, watermark %d -> %d", len(recs), before, l.ring.exported)
	}
	// Cursor behind the window delivers records but is a 409 for the caller,
	// so the watermark stays put.
	recs, _ = l.RecordsAfterChecked(0, 100)
	if len(recs) == 0 || l.ring.exported != before {
		t.Fatalf("behind window: %d records, watermark %d -> %d", len(recs), before, l.ring.exported)
	}
}

func st0(l *Logger) uint64 { return l.Stats().OldestCursor - 1 }

func TestPreAuthSinkLinesAreTruncated(t *testing.T) {
	dest := filepath.Join(t.TempDir(), "audit.log")
	l, closer, err := New(dest, 16)
	if err != nil {
		t.Fatal(err)
	}
	long := "/" + strings.Repeat("p", 1<<16)
	longActor := strings.Repeat("a", 1<<12)
	l.RateLimited(longActor, "GET", long)
	l.AuthFailure(longActor, strings.Repeat("M", 500), long)
	l.APIRequest(longActor, "GET", long, OutcomeDenied, 403, 1)
	l.APIRequest(longActor, "GET", long, OutcomeAllowed, 200, 1, WithBudgeted())
	l.APIRequest("10.0.0.1", "GET", long, OutcomeAllowed, 200, 1, WithKeyID("k1"))
	closer()

	data, err := os.ReadFile(dest)
	if err != nil {
		t.Fatal(err)
	}
	lines := bytes.Split(bytes.TrimSpace(data), []byte("\n"))
	if len(lines) != 5 {
		t.Fatalf("got %d lines, want 5", len(lines))
	}
	for i, line := range lines {
		var m map[string]any
		if err := json.Unmarshal(line, &m); err != nil {
			t.Fatalf("line %d: %v", i, err)
		}
		path := m["path"].(string)
		if len(path) != 4096 || !strings.HasSuffix(path, "[truncated]") {
			t.Fatalf("line %d: path length %d, want truncated to 4096", i, len(path))
		}
		if i < 4 {
			if a := m["actor"].(string); len(a) > 256 || !strings.HasSuffix(a, "[truncated]") {
				t.Fatalf("line %d: actor length %d", i, len(a))
			}
		}
	}
	var m map[string]any
	_ = json.Unmarshal(lines[1], &m)
	if len(m["method"].(string)) > 64 {
		t.Fatalf("method not truncated: %d", len(m["method"].(string)))
	}
}
