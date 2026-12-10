// SPDX-License-Identifier: MIT

package audit

import (
	"testing"
)

// BenchmarkAPIRequest measures the audit write each proxied request pays, into
// the in-memory ring only and with the caller attribution a signed request
// carries.
func BenchmarkAPIRequest(b *testing.B) {
	l, cleanup, err := New("", 1000)
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(cleanup)
	b.Run("plain", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			l.APIRequest("192.0.2.10", "GET", "/containers/json", OutcomeAllowed, 200, 1.5)
		}
	})
	b.Run("with_caller", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			l.APIRequest("192.0.2.10", "GET", "/containers/json", OutcomeAllowed, 200, 1.5, WithCaller("0123456789abcdef", "full"))
		}
	})
	b.Run("denied_with_reason", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			l.APIRequest("192.0.2.10", "POST", "/containers/abc/start", OutcomeDenied, 403, 0, WithCaller("0123456789abcdef", "readonly"), WithReason(ReasonRoleForbidden))
		}
	})
}
