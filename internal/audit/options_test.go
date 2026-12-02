// SPDX-License-Identifier: MIT

package audit

import "testing"

func TestOptionHelpersResolveEveryOption(t *testing.T) {
	t.Parallel()
	opts := []Option{WithKeyID("k1"), WithReason("why"), WithBudgeted()}
	if got := keyIDOf(opts); got != "k1" {
		t.Errorf("keyIDOf = %q, want k1", got)
	}
	if got := reasonOf(opts); got != "why" {
		t.Errorf("reasonOf = %q, want why", got)
	}
	if !budgetedOf(opts) {
		t.Error("budgetedOf = false, want true")
	}
	if keyIDOf(nil) != "" || reasonOf(nil) != "" || budgetedOf(nil) {
		t.Error("no options must resolve to the zero values")
	}
}

// A record written without options is the common case, so resolving them must
// not allocate.
func TestOptionHelpersDoNotAllocateWithoutOptions(t *testing.T) {
	if got := testing.AllocsPerRun(100, func() {
		_ = keyIDOf(nil)
		_ = reasonOf(nil)
		_ = budgetedOf(nil)
	}); got != 0 {
		t.Fatalf("option helpers allocated %v times with no options, want 0", got)
	}
}
