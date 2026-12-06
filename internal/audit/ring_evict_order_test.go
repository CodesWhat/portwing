// SPDX-License-Identifier: MIT

package audit

import (
	"fmt"
	"math/rand"
	"testing"
	"time"
)

// refRing is the original slice-shifting ring, kept as a reference model. It
// finds the oldest pre-auth record by walking the ring and closes the gap by
// shifting, so it is slow but obviously right; ring must agree with it.
type refRing struct {
	recs     []Record // oldest first
	capacity int
	next     uint64
}

func (m *refRing) push(r Record) {
	preAuth := isPreAuthDenial(r)
	if preAuth {
		budget := preAuthBudget(m.capacity)
		if budget == 0 {
			return
		}
		for i := len(m.recs) - 1; i >= 0; i-- {
			rec := &m.recs[i]
			if r.Time.Sub(rec.Time) >= preAuthCoalesceWindow {
				break
			}
			if isPreAuthDenial(*rec) && sameDenial(*rec, r) {
				if rec.Count == 0 {
					rec.Count = 1
				}
				rec.Count++
				return
			}
		}
		n := 0
		for _, rec := range m.recs {
			if isPreAuthDenial(rec) {
				n++
			}
		}
		if n >= budget {
			for i, rec := range m.recs {
				if isPreAuthDenial(rec) {
					m.recs = append(m.recs[:i], m.recs[i+1:]...)
					break
				}
			}
		}
	}
	if len(m.recs) == m.capacity {
		m.recs = m.recs[1:]
	}
	m.next++
	r.Cursor = m.next
	m.recs = append(m.recs, r)
}

// Pins which record a pre-auth eviction takes: the oldest pre-auth one, even
// when privileged records are older, leaving everything else in order.
func TestRingPreAuthEvictionOrder(t *testing.T) {
	t.Parallel()
	rb := newRing(8) // budget 2
	at := func(i int) time.Time { return preAuthTestEpoch.Add(time.Duration(i) * time.Minute) }
	rb.push(privilegedRecord(at(0), 0))      // cursor 1
	rb.push(preAuthDenial(at(1), "a", "/a")) // cursor 2
	rb.push(privilegedRecord(at(2), 1))      // cursor 3
	rb.push(preAuthDenial(at(3), "b", "/b")) // cursor 4
	rb.push(preAuthDenial(at(4), "c", "/c")) // cursor 5: evicts a (cursor 2)
	rb.push(preAuthDenial(at(5), "d", "/d")) // cursor 6: evicts b (cursor 4)

	recs, oldest, latest := rb.recordsAfter(0, 0)
	var cursors []uint64
	for _, r := range recs {
		cursors = append(cursors, r.Cursor)
	}
	if fmt.Sprint(cursors) != "[1 3 5 6]" {
		t.Fatalf("cursors after evictions = %v, want [1 3 5 6]", cursors)
	}
	if oldest != 1 || latest != 6 {
		t.Fatalf("window = %d..%d, want 1..6", oldest, latest)
	}
	if rb.preAuth != 2 {
		t.Fatalf("pre-auth tally = %d, want 2", rb.preAuth)
	}
	// The freed slots are reused: fill to capacity, then wrap over the oldest.
	for i := 0; i < 6; i++ {
		rb.push(privilegedRecord(at(10+i), 10+i))
	}
	if records, capacity, oldest, latest := rb.stats(); records != 8 || capacity != 8 || oldest != 5 || latest != 12 {
		t.Fatalf("stats = %d/%d %d..%d, want 8/8 5..12", records, capacity, oldest, latest)
	}
	rb.push(privilegedRecord(at(20), 20)) // wraps over cursor 5
	if _, _, oldest, _ := rb.stats(); oldest != 6 {
		t.Fatalf("oldest cursor after wrap = %d, want 6", oldest)
	}
}

// The ring must match the original algorithm record for record under a mix of
// privileged records, distinct and repeated denials, and wrap-around.
func TestRingMatchesReferenceModel(t *testing.T) {
	t.Parallel()
	for _, capacity := range []int{1, 3, 4, 5, 8, 16, 64} {
		rng := rand.New(rand.NewSource(int64(capacity)))
		rb := newRing(capacity)
		ref := &refRing{capacity: capacity}
		now := preAuthTestEpoch
		for step := 0; step < 4000; step++ {
			now = now.Add(time.Duration(rng.Intn(4000)) * time.Millisecond)
			var r Record
			switch rng.Intn(4) {
			case 0:
				r = privilegedRecord(now, step)
			case 1:
				r = preAuthDenial(now, fmt.Sprintf("src-%d", rng.Intn(3)), "/same")
			default:
				r = preAuthDenial(now, fmt.Sprintf("src-%d", step), "/x")
			}
			rb.push(r)
			ref.push(r)

			got, oldest, latest := rb.recordsAfter(0, 0)
			if len(got) != len(ref.recs) {
				t.Fatalf("cap %d step %d: %d records, reference has %d", capacity, step, len(got), len(ref.recs))
			}
			for i := range got {
				if got[i] != ref.recs[i] {
					t.Fatalf("cap %d step %d: record %d = %+v, reference %+v", capacity, step, i, got[i], ref.recs[i])
				}
			}
			if latest != ref.next {
				t.Fatalf("cap %d step %d: latest cursor %d, reference %d", capacity, step, latest, ref.next)
			}
			if len(got) > 0 && oldest != ref.recs[0].Cursor {
				t.Fatalf("cap %d step %d: oldest cursor %d, reference %d", capacity, step, oldest, ref.recs[0].Cursor)
			}
			newest := rb.records(0)
			for i := range newest {
				if newest[i] != ref.recs[len(ref.recs)-1-i] {
					t.Fatalf("cap %d step %d: records(0)[%d] mismatch", capacity, step, i)
				}
			}
		}
	}
}
