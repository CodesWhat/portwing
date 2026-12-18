// SPDX-License-Identifier: MIT

package config

import (
	"net/netip"
	"strings"
	"testing"
)

// sourceFuzzSeedEntries are shared by both source allowlist targets. Newlines
// separate entries, so one seed can carry a whole ALLOWED_CIDRS list.
var sourceFuzzSeedEntries = []string{
	"10.0.0.0/8",
	"192.168.1.5",
	"2001:db8::/32",
	"::1",
	"fe80::1%eth0",
	"fe80::/10",
	"0.0.0.0/0",
	"::/0",
	"::ffff:10.0.0.0/104",
	"::ffff:10.1.2.3",
	"::ffff:0.0.0.0/96",
	"::ffff:0.0.0.0/95",
	"  172.16.0.0/12  ",
	"10.0.0.0/8\n2001:db8::/32",
	"10.0.0.0/8,192.168.0.0/16",
	"10.0.0.1/33",
	"10.0.0.0/",
	"/8",
	"",
	"\n",
	"not-an-ip",
	"1.2.3.4/8\n::ffff:1.2.3.4",
	"127.0.0.1",
	"0:0:0:0:0:ffff:7f00:1",
	"\x00",
	"999.1.1.1",
	"1.2.3",
}

// sourceFuzzSeedAddrs probe the matcher: plain, loopback, mapped, zoned,
// unspecified and junk.
var sourceFuzzSeedAddrs = []string{
	"10.1.2.3",
	"::ffff:10.1.2.3",
	"192.168.1.5",
	"127.0.0.1",
	"::1",
	"::ffff:127.0.0.1",
	"2001:db8::1",
	"fe80::1%eth0",
	"0.0.0.0",
	"::",
	"255.255.255.255",
	"",
	"junk",
}

// parseSourceFuzzEntries splits fuzz input into list entries.
func parseSourceFuzzEntries(raw string) []string {
	return strings.Split(raw, "\n")
}

// mappedSourceAddr returns the IPv4-mapped IPv6 form of a, or false when a is
// not plain IPv4.
func mappedSourceAddr(a netip.Addr) (netip.Addr, bool) {
	if !a.Is4() {
		return netip.Addr{}, false
	}
	return netip.AddrFrom16(a.As16()), true
}

// checkSourceFuzzProbe checks one allowlist against one peer and client
// address and returns a description of the first broken property, or "".
// It returns no testing type so ClusterFuzzLite's shim can build the file.
func checkSourceFuzzProbe(list *SourceAllowlist, reparsed *SourceAllowlist, peer, client netip.Addr) string {
	verdict := list.Admits(peer, client)

	if list == nil {
		if !verdict {
			return "nil allowlist refused " + client.String()
		}
		return ""
	}

	if !client.IsValid() {
		if verdict {
			return "invalid client admitted"
		}
		return ""
	}

	// The documented contract: a direct loopback connection, otherwise
	// membership of the unmapped, zone-free client in a listed network.
	unmapped := client.WithZone("").Unmap()
	want := false
	if peer.IsValid() {
		p := peer.WithZone("").Unmap()
		if p.IsLoopback() && p == unmapped {
			want = true
		}
	}
	if !want {
		for _, p := range list.prefixes {
			if p.Contains(unmapped) {
				want = true
				break
			}
		}
	}
	if verdict != want {
		return "verdict " + boolWord(verdict) + " but contract says " + boolWord(want) + " for peer " + peer.String() + " client " + client.String()
	}

	// A zone never changes the verdict.
	if got := list.Admits(peer.WithZone(""), client.WithZone("")); got != verdict {
		return "zone changed the verdict for " + client.String()
	}

	// IPv4 and its v4-mapped IPv6 spelling are one address.
	if mc, ok := mappedSourceAddr(client); ok {
		mp := peer
		if m, isV4 := mappedSourceAddr(peer); isV4 {
			mp = m
		}
		if got := list.Admits(mp, mc); got != verdict {
			return "mapped form of " + client.String() + " got a different verdict"
		}
	}

	// A /0 entry admits its whole family.
	for _, p := range list.zeroLengthPrefixes() {
		if p.Addr().Is4() == unmapped.Is4() && !verdict {
			return p.String() + " refused " + client.String()
		}
	}

	// The canonical form of every entry parses back to the same verdicts.
	if reparsed != nil {
		if got := reparsed.Admits(peer, client); got != verdict {
			return "re-parsed canonical form changed the verdict for " + client.String()
		}
	}
	return ""
}

func boolWord(b bool) string {
	if b {
		return "admit"
	}
	return "refuse"
}

// reparseSourceCanonical rebuilds an allowlist from each stored prefix's
// String() form.
func reparseSourceCanonical(list *SourceAllowlist) (*SourceAllowlist, error) {
	if list == nil {
		return nil, nil
	}
	canonical := make([]string, 0, len(list.prefixes))
	for _, p := range list.prefixes {
		canonical = append(canonical, p.String())
	}
	return ParseSourceAllowlist(canonical)
}

// FuzzParseSourceAllowlist feeds newline-separated ALLOWED_CIDRS entries to
// the parser. Nothing may panic, a rejected list is never a partial one, every
// stored prefix is canonical (masked, zone-free, IPv4-mapped forms unmapped),
// each entry's own network address is admitted, and the String() form of every
// stored prefix parses back to the same list.
func FuzzParseSourceAllowlist(f *testing.F) {
	for _, s := range sourceFuzzSeedEntries {
		f.Add(s)
	}

	f.Fuzz(func(t *testing.T, raw string) {
		entries := parseSourceFuzzEntries(raw)
		list, err := ParseSourceAllowlist(entries)
		if err != nil {
			if list != nil {
				t.Fatalf("parse error %v returned a non-nil allowlist for %q", err, raw)
			}
			return
		}
		if list == nil {
			t.Fatalf("no error but a nil allowlist for %d entries %q", len(entries), raw)
		}
		if len(list.prefixes) != len(entries) {
			t.Fatalf("%d entries produced %d prefixes", len(entries), len(list.prefixes))
		}

		for _, p := range list.prefixes {
			if !p.IsValid() {
				t.Fatalf("invalid stored prefix for %q", raw)
			}
			if p != p.Masked() {
				t.Fatalf("stored prefix %s is not masked", p)
			}
			if p.Addr().Zone() != "" {
				t.Fatalf("stored prefix %s carries a zone", p)
			}
			if p.Addr().Is4In6() {
				t.Fatalf("stored prefix %s was not unmapped", p)
			}
			if !list.Admits(netip.Addr{}, p.Addr()) {
				t.Fatalf("allowlist %q refused its own entry address %s", raw, p.Addr())
			}
		}

		reparsed, err := reparseSourceCanonical(list)
		if err != nil {
			t.Fatalf("canonical form of %q failed to parse: %v", raw, err)
		}
		if reparsed == nil || len(reparsed.prefixes) != len(list.prefixes) {
			t.Fatalf("canonical form of %q changed the entry count", raw)
		}
		for i := range list.prefixes {
			if reparsed.prefixes[i] != list.prefixes[i] {
				t.Fatalf("canonical form changed prefix %d: %s != %s", i, reparsed.prefixes[i], list.prefixes[i])
			}
		}

		// Probe with each entry's address and its mapped spelling.
		for _, p := range list.prefixes {
			a := p.Addr()
			if msg := checkSourceFuzzProbe(list, reparsed, a, a); msg != "" {
				t.Fatalf("%s (list %q)", msg, raw)
			}
		}
	})
}

// FuzzSourceAllowlistAdmits parses a list and checks it against an arbitrary
// peer and client address. Admits must follow its documented contract: nil
// admits all, an invalid client is refused, a direct loopback connection is
// admitted, and otherwise the unmapped client must sit in a listed network.
// Zones and the IPv4-mapped spelling never change a verdict, a /0 entry
// admits its whole family, and the re-parsed String() form agrees.
func FuzzSourceAllowlistAdmits(f *testing.F) {
	for i, e := range sourceFuzzSeedEntries {
		a := sourceFuzzSeedAddrs[i%len(sourceFuzzSeedAddrs)]
		b := sourceFuzzSeedAddrs[(i+3)%len(sourceFuzzSeedAddrs)]
		f.Add(e, a, b)
	}
	f.Add("10.0.0.0/8", "127.0.0.1", "127.0.0.1")
	f.Add("10.0.0.0/8", "127.0.0.1", "10.1.1.1")
	f.Add("10.0.0.0/8", "127.0.0.1", "::ffff:127.0.0.1")
	f.Add("10.0.0.0/8", "::1", "::1")
	f.Add("0.0.0.0/0", "", "")
	f.Add("::/0", "::ffff:1.2.3.4", "::ffff:1.2.3.4")

	f.Fuzz(func(t *testing.T, raw, peerRaw, clientRaw string) {
		list, err := ParseSourceAllowlist(parseSourceFuzzEntries(raw))
		if err != nil {
			if list != nil {
				t.Fatalf("parse error %v returned a non-nil allowlist", err)
			}
			return
		}
		reparsed, err := reparseSourceCanonical(list)
		if err != nil {
			t.Fatalf("canonical form of %q failed to parse: %v", raw, err)
		}

		// Unparseable input is the zero Addr, which Admits must refuse.
		peer, _ := netip.ParseAddr(peerRaw)
		client, _ := netip.ParseAddr(clientRaw)

		if msg := checkSourceFuzzProbe(list, reparsed, peer, client); msg != "" {
			t.Fatalf("%s (list %q peer %q client %q)", msg, raw, peerRaw, clientRaw)
		}
		if msg := checkSourceFuzzProbe(list, reparsed, client, client); msg != "" {
			t.Fatalf("%s (list %q direct client %q)", msg, raw, clientRaw)
		}
		if msg := checkSourceFuzzProbe(nil, nil, peer, client); msg != "" {
			t.Fatalf("%s", msg)
		}
	})
}
