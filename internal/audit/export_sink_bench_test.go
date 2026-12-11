// SPDX-License-Identifier: MIT

package audit

import (
	"path/filepath"
	"strings"
	"testing"
)

// BenchmarkExportNearTip measures a limited export whose cursor sits just
// below the newest record of a full ring. Cost must follow what is returned,
// not the ring size.
func BenchmarkExportNearTip(b *testing.B) {
	const capacity = 65536
	rb := newRing(capacity)
	for i := 0; i < capacity+100; i++ {
		rb.push(privilegedRecord(preAuthTestEpoch, i))
	}
	after := rb.nextCur - 50
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		out, _, _ := rb.exportAfterChecked(after, 100, true)
		if len(out) != 50 {
			b.Fatalf("got %d records", len(out))
		}
	}
}

// BenchmarkPreAuthDenialFileSink measures a denial flood with a long path
// against a file sink.
func BenchmarkPreAuthDenialFileSink(b *testing.B) {
	l, closer, err := New(filepath.Join(b.TempDir(), "audit.log"), 256)
	if err != nil {
		b.Fatal(err)
	}
	defer closer()
	path := "/" + strings.Repeat("a", 64*1024)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		l.RateLimited("203.0.113.9", "GET", path)
	}
}
