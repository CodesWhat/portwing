// SPDX-License-Identifier: MIT

//go:build !windows && !solaris && !aix

package auth

import (
	"errors"
	"net/http"
	"os"
	"testing"
)

// Not parallel: swaps the package-level flockCall seam.
func TestEnroller_LockFailureFailsClosedAndStaysArmed(t *testing.T) {
	e, _, path := setupEnroller(t, "secrettok")
	previous := flockCall
	t.Cleanup(func() { flockCall = previous })
	flockCall = func(int, int) error { return errors.New("simulated flock failure") }

	if code := enrollOnce(t, e, "secrettok"); code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500", code)
	}
	if data, err := os.ReadFile(path); err != nil || len(data) != 0 {
		t.Fatalf("failed lock still wrote state: %q, %v", data, err)
	}
	if !e.Armed() {
		t.Fatal("a lock failure before any write must leave the credential armed")
	}
	flockCall = previous
	if code := enrollOnce(t, e, "secrettok"); code != http.StatusOK {
		t.Fatalf("retry after lock recovers = %d, want 200", code)
	}
}
