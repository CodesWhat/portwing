// SPDX-License-Identifier: MIT

package auth

import (
	"net/http"
	"strings"
	"sync"
	"testing"
)

// Two Enrollers armed from the same file model two agent processes sharing a
// writable authorized_keys and bootstrap credential. The lock on the file is
// what lets exactly one of them enroll.
func armedPair(t *testing.T) (a, b *Enroller, path string) {
	t.Helper()
	a, reg, path := setupEnroller(t, "secrettok")
	b = NewEnroller("secrettok", path, reg)
	if !a.Armed() || !b.Armed() {
		t.Fatal("both enrollers should start armed")
	}
	return a, b, path
}

func TestEnroller_TwoArmedProcessesSequentialEnrollOnce(t *testing.T) {
	t.Parallel()
	a, b, path := armedPair(t)
	if code := enrollOnce(t, a, "secrettok"); code != http.StatusOK {
		t.Fatalf("first enrollment = %d, want 200", code)
	}
	if code := enrollOnce(t, b, "secrettok"); code != http.StatusUnauthorized {
		t.Fatalf("second armed process = %d, want 401", code)
	}
	if b.Armed() {
		t.Fatal("losing process stayed armed")
	}
	data := readFile(t, path)
	if got := strings.Count(data, "enrolled:"); got != 1 {
		t.Fatalf("persisted %d enrolled keys, want 1:\n%s", got, data)
	}
	if got := strings.Count(data, enrollmentBurnMarker); got != 1 {
		t.Fatalf("persisted %d burn lines, want 1:\n%s", got, data)
	}
	if NewEnroller("secrettok", path, NewKeyRegistry(path)).Armed() {
		t.Fatal("restart re-armed after enrollment")
	}
}

func TestEnroller_TwoArmedProcessesConcurrentEnrollOnce(t *testing.T) {
	t.Parallel()
	a, b, path := armedPair(t)
	const attempts = 8
	codes := make([]int, attempts)
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := range attempts {
		wg.Add(1)
		go func() {
			defer wg.Done()
			e := a
			if i%2 == 1 {
				e = b
			}
			<-start
			codes[i] = enrollOnce(t, e, "secrettok")
		}()
	}
	close(start)
	wg.Wait()

	ok, denied := 0, 0
	for _, c := range codes {
		switch c {
		case http.StatusOK:
			ok++
		case http.StatusUnauthorized:
			denied++
		default:
			t.Fatalf("unexpected status %d in %v", c, codes)
		}
	}
	if ok != 1 || denied != attempts-1 {
		t.Fatalf("statuses = %v, want exactly one 200 and %d 401", codes, attempts-1)
	}
	data := readFile(t, path)
	if got := strings.Count(data, "enrolled:"); got != 1 {
		t.Fatalf("persisted %d enrolled keys, want 1:\n%s", got, data)
	}
	if a.Armed() || b.Armed() {
		t.Fatal("an enroller stayed armed after the credential was spent")
	}
}

func TestEnroller_ArmedProcessHonoursBurnWithDifferentKeyPresent(t *testing.T) {
	t.Parallel()
	a, b, path := armedPair(t)
	if code := enrollOnce(t, a, "secrettok"); code != http.StatusOK {
		t.Fatalf("first enrollment = %d, want 200", code)
	}
	before := readFile(t, path)
	if code := enrollOnce(t, b, "secrettok"); code != http.StatusUnauthorized {
		t.Fatalf("second = %d, want 401", code)
	}
	if after := readFile(t, path); after != before {
		t.Fatalf("losing enrollment changed authorized_keys:\n%s\n---\n%s", before, after)
	}
}
