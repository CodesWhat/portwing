// SPDX-License-Identifier: MIT

package sandbox

import (
	"strings"
	"testing"
)

func TestDecodePolicySizeLimit(t *testing.T) {
	atLimit := "{}" + strings.Repeat(" ", maxPolicySize-2)
	if _, err := DecodePolicy(strings.NewReader(atLimit)); err != nil {
		t.Fatalf("exact limit: %v", err)
	}
	for _, suffix := range []string{" ", "{}"} {
		if _, err := DecodePolicy(strings.NewReader(atLimit + suffix)); err == nil {
			t.Fatalf("accepted extra %q beyond policy limit", suffix)
		}
	}
}

func TestDecodePolicyWithoutReader(t *testing.T) {
	if _, err := DecodePolicy(nil); err == nil || err.Error() != "no policy descriptor" {
		t.Fatalf("DecodePolicy(nil) = %v", err)
	}
}
