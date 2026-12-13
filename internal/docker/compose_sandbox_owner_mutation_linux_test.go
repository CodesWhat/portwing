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
