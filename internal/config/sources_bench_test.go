// SPDX-License-Identifier: MIT

package config

import (
	"fmt"
	"net/netip"
	"testing"
)

// benchSourceEntries builds n non-overlapping entries, alternating v4 and v6, so a probe of either family has to walk past the other family's
// entries on a miss.
func benchSourceEntries(n int) []string {
	entries := make([]string, 0, n)
	for i := 0; i < n; i++ {
		if i%2 == 0 {
			entries = append(entries, fmt.Sprintf("10.%d.0.0/16", i))
		} else {
			entries = append(entries, fmt.Sprintf("2001:db8:%x::/48", i))
		}
	}
	return entries
}

// BenchmarkSourceAllowlistAdmits measures the per-request ALLOWED_CIDRS check
// for 1, 10 and 100 entries. A hit probes the last matching entry of its
// family, which is the worst case for a linear scan.
func BenchmarkSourceAllowlistAdmits(b *testing.B) {
	for _, n := range []int{1, 10, 100} {
		list, err := ParseSourceAllowlist(benchSourceEntries(n))
		if err != nil {
			b.Fatal(err)
		}
		lastV4 := 0
		lastV6 := -1
		for i := 0; i < n; i++ {
			if i%2 == 0 {
				lastV4 = i
			} else {
				lastV6 = i
			}
		}
		type probe struct {
			name   string
			client netip.Addr
		}
		probes := []probe{{"v4_hit", netip.MustParseAddr(fmt.Sprintf("10.%d.3.4", lastV4))}}
		if lastV6 >= 0 {
			probes = append(probes, probe{"v6_hit", netip.MustParseAddr(fmt.Sprintf("2001:db8:%x::9", lastV6))})
		}
		probes = append(probes,
			probe{"v4_miss", netip.MustParseAddr("203.0.113.9")},
			probe{"v6_miss", netip.MustParseAddr("2001:4860::1")})
		for _, tc := range probes {
			peer := netip.MustParseAddr("192.0.2.1")
			b.Run(fmt.Sprintf("n%d/%s", n, tc.name), func(b *testing.B) {
				want := tc.name == "v4_hit" || tc.name == "v6_hit"
				if got := list.Admits(peer, tc.client); got != want {
					b.Fatalf("Admits(%s) = %v, want %v", tc.client, got, want)
				}
				b.ReportAllocs()
				for b.Loop() {
					_ = list.Admits(peer, tc.client)
				}
			})
		}
	}
}
