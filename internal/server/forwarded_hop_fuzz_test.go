// SPDX-License-Identifier: MIT

package server

import (
	"net/netip"
	"strings"
	"testing"
)

// FuzzParseForwardedHop feeds arbitrary X-Forwarded-For and X-Real-IP hop text
// to the parser that decides which client address the rate limiter keys on.
// Any remote peer can send these bytes. The parser may not panic, a refusal
// must be a zero address, and an accepted hop must come back in the one
// canonical form the limiter compares: valid, IPv4-mapped IPv6 unmapped, no
// zone, and stable when parsed again.
func FuzzParseForwardedHop(f *testing.F) {
	f.Add("203.0.113.7")
	f.Add("203.0.113.7:51820")
	f.Add("  203.0.113.7  ")
	f.Add("2001:db8::1")
	f.Add("[2001:db8::1]:443")
	f.Add("::ffff:192.0.2.1")
	f.Add("[::ffff:192.0.2.1]:80")
	f.Add("fe80::1%eth0")
	f.Add("[fe80::1%eth0]:8080")
	f.Add("")
	f.Add("   ")
	f.Add("unknown")
	f.Add("_hidden")
	f.Add("for=203.0.113.7")
	f.Add("203.0.113.7:99999")
	f.Add("203.0.113.7\x00")
	f.Add("\x00")
	f.Add("٢٠٣.0.113.7")
	f.Add("1.2.3.4.5")
	f.Add("256.1.1.1")
	f.Add(strings.Repeat("1", 4096))
	f.Add("[" + strings.Repeat(":", 4096) + "]")

	f.Fuzz(func(t *testing.T, hop string) {
		addr, ok := parseForwardedHop(hop)
		if !ok {
			if addr != (netip.Addr{}) {
				t.Fatalf("parseForwardedHop(%q) refused but returned %v", hop, addr)
			}
			return
		}
		if !addr.IsValid() {
			t.Fatalf("parseForwardedHop(%q) accepted an invalid address", hop)
		}
		if addr.Zone() != "" {
			t.Fatalf("parseForwardedHop(%q) = %v, kept the zone", hop, addr)
		}
		if addr.Is4In6() {
			t.Fatalf("parseForwardedHop(%q) = %v, left an IPv4-mapped address mapped", hop, addr)
		}
		again, ok := parseForwardedHop(addr.String())
		if !ok || again != addr {
			t.Fatalf("parseForwardedHop(%q) = %v does not survive its own text: got %v, %v", hop, addr, again, ok)
		}
	})
}
