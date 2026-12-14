// SPDX-License-Identifier: MIT

package audit

import (
	"strings"
	"testing"
)

// BenchmarkBoundField measures the cap every caller-supplied audit field pays:
// the fits-already path is a length compare, the cut path builds one string.
func BenchmarkBoundField(b *testing.B) {
	short := "/containers/0123456789abcdef/json"
	long := "/" + strings.Repeat("p", 8192)
	b.Run("fits", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			boundField(short, maxTextBytes)
		}
	})
	b.Run("cut", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			boundField(long, maxTextBytes)
		}
	})
}
