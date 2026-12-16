// SPDX-License-Identifier: MIT

package docker

import (
	"strings"
	"testing"
)

// A stat line that starts with ')' has its fields counted from index zero of
// the text after it.
func TestParseProcStartTimeAcceptsALeadingParenthesis(t *testing.T) {
	stat := ")" + strings.Repeat(" 0", 19) + " 12345"
	got, ok := parseProcStartTime([]byte(stat))
	if !ok || got != 12345 {
		t.Fatalf("parseProcStartTime = %d, %v, want 12345", got, ok)
	}
	if _, ok := parseProcStartTime([]byte("no parenthesis")); ok {
		t.Fatal("a stat line with no ')' was parsed")
	}
}

func TestParseProcGroupState(t *testing.T) {
	state, pgrp, ok := parseProcGroupState([]byte("42 (a) b)) Z 1 777 777 0 -1"))
	if !ok || state != 'Z' || pgrp != 777 {
		t.Fatalf("parseProcGroupState = %c, %d, %v, want Z, 777, true", state, pgrp, ok)
	}
	for _, bad := range []string{"no parenthesis", "1 (a) S 1", "1 (a) SS 1 2", "1 (a) S 1 x"} {
		if _, _, ok := parseProcGroupState([]byte(bad)); ok {
			t.Errorf("parseProcGroupState(%q) ok, want false", bad)
		}
	}
}

// A stat line that starts with ')' has its fields counted from index zero of
// the text after it.
func TestParseProcGroupStateAcceptsALeadingParenthesis(t *testing.T) {
	state, pgrp, ok := parseProcGroupState([]byte(") S 1 777"))
	if !ok || state != 'S' || pgrp != 777 {
		t.Fatalf("parseProcGroupState = %c, %d, %v, want S, 777, true", state, pgrp, ok)
	}
}
