// SPDX-License-Identifier: MIT

package audit

import "testing"

// recordsAfterLocked starts from whichever end of the ring is nearer in cursor
// terms. The records returned are the same either way, so the choice shows only
// in how the result is sized: a walk back from the tip returns exactly what it
// found, a walk forward from the oldest record is sized to the ring (or the
// limit). Each cursor is checked against the end it must have started from,
// including the tie, which walks back.
func TestRecordsAfterPicksNearerEnd(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name     string
		capacity int
		pushes   int
	}{
		{name: "odd window, nothing evicted", capacity: 16, pushes: 9},
		{name: "even window, nothing evicted", capacity: 16, pushes: 10},
		{name: "window after evictions", capacity: 5, pushes: 12},
		{name: "window after evictions, even", capacity: 6, pushes: 13},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			rb := newRing(tc.capacity)
			for i := 0; i < tc.pushes; i++ {
				rb.push(privilegedRecord(preAuthTestEpoch, i))
			}
			recs, oldest, latest := rb.recordsAfter(0, 0)
			size := len(recs)
			if oldest != recs[0].Cursor || latest != uint64(tc.pushes) {
				t.Fatalf("window = [%d,%d], want [%d,%d]", oldest, latest, recs[0].Cursor, tc.pushes)
			}

			for after := oldest; after < latest; after++ {
				out, _, _ := rb.recordsAfter(after, 0)
				if len(out) != int(latest-after) || out[0].Cursor != after+1 {
					t.Fatalf("after %d: got %d records starting %d", after, len(out), out[0].Cursor)
				}
				wantCap := len(out) // walked back from the tip
				if after-oldest < latest-after {
					wantCap = size // walked forward from the oldest record
				}
				if cap(out) != wantCap {
					t.Fatalf("after %d (window [%d,%d]): cap = %d, want %d", after, oldest, latest, cap(out), wantCap)
				}
			}
		})
	}
}

// A zero limit means no limit, so the result is sized to what the walk can
// yield and not to zero.
func TestRecordsAfterZeroLimitIsSizedToTheWalk(t *testing.T) {
	t.Parallel()
	rb := newRing(16)
	for i := 0; i < 11; i++ {
		rb.push(privilegedRecord(preAuthTestEpoch, i))
	}
	out, _, _ := rb.recordsAfter(0, 0)
	if len(out) != 11 || cap(out) != 11 {
		t.Fatalf("len/cap = %d/%d, want 11/11", len(out), cap(out))
	}
	out, _, _ = rb.recordsAfter(9, 0)
	if len(out) != 2 || cap(out) != 2 {
		t.Fatalf("len/cap = %d/%d, want 2/2", len(out), cap(out))
	}
}
