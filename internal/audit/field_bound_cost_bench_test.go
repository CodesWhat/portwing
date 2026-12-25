// SPDX-License-Identifier: MIT

package audit

import (
	"strings"
	"testing"
)

// BenchmarkBoundFieldCost guards what a field costs: a value that fits with no
// line break is a pair of vectorised searches and no allocation, a long one is
// one allocation and a bulk copy rather than a walk over every rune.
func BenchmarkBoundFieldCost(b *testing.B) {
	cases := []struct{ name, value string }{
		{"fits", "/containers/0123456789abcdef/json"},
		{"fits_newline", "/containers/0123456789abcdef/json\nGET /x\r\n"},
		{"cut_ascii", "/" + strings.Repeat("p", 8192)},
		{"cut_multibyte", strings.Repeat("é", 4096)},
		{"cut_newlines", strings.Repeat("a\n", 4096)},
		{"cut_newline_then_clean", "\n" + strings.Repeat("p", 8192)},
		{"cut_sparse_newlines", strings.Repeat(strings.Repeat("p", 200)+"\n", 40)},
	}
	for _, tc := range cases {
		b.Run(tc.name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				boundField(tc.value, maxTextBytes)
			}
		})
	}
}
