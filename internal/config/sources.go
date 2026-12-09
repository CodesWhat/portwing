// SPDX-License-Identifier: MIT

package config

import (
	"errors"
	"fmt"
	"net/netip"
	"strings"
)

// SourceAllowlist is the set of client networks ALLOWED_CIDRS admits. A nil
// list, and one parsed from no entries, restricts nothing. A direct loopback
// connection is always admitted so the image health check and local probes
// keep working.
type SourceAllowlist struct {
	prefixes []netip.Prefix
}

// ParseSourceAllowlist validates ALLOWED_CIDRS entries. Each is a CIDR or a
// bare IP (a /32 or /128). IPv4-mapped IPv6 entries are unmapped, so
// ::ffff:10.0.0.0/104 and 10.0.0.0/8 style spellings match plain IPv4 peers.
// An invalid entry is an error that names it. No entries yields nil, which
// means no restriction.
func ParseSourceAllowlist(entries []string) (*SourceAllowlist, error) {
	prefixes := make([]netip.Prefix, 0, len(entries))
	for _, entry := range entries {
		p, err := parseSourcePrefix(entry)
		if err != nil {
			return nil, fmt.Errorf("invalid entry %q: %w", entry, err)
		}
		prefixes = append(prefixes, p)
	}
	if len(prefixes) == 0 {
		return nil, nil
	}
	return &SourceAllowlist{prefixes: prefixes}, nil
}

func parseSourcePrefix(entry string) (netip.Prefix, error) {
	s := strings.TrimSpace(entry)
	if s == "" {
		return netip.Prefix{}, errors.New("empty entry")
	}
	if !strings.Contains(s, "/") {
		addr, err := netip.ParseAddr(s)
		if err != nil {
			return netip.Prefix{}, err
		}
		if addr.Zone() != "" {
			return netip.Prefix{}, errors.New("zones are not allowed")
		}
		addr = addr.Unmap()
		return netip.PrefixFrom(addr, addr.BitLen()), nil
	}
	p, err := netip.ParsePrefix(s)
	if err != nil {
		return netip.Prefix{}, err
	}
	// An IPv4-mapped prefix shorter than the mapping itself (/0 to /95)
	// can't be expressed as IPv4, so it is refused rather than guessed at.
	if p.Addr().Is4In6() {
		if p.Bits() < 96 {
			return netip.Prefix{}, errors.New("IPv4-mapped prefix must be at least /96")
		}
		return netip.PrefixFrom(p.Addr().Unmap(), p.Bits()-96).Masked(), nil
	}
	return p.Masked(), nil
}

// Admits reports whether client may reach the listener. peer is the TCP peer
// of the connection and client the address resolved for the request, which
// differs from peer only when a trusted proxy forwarded one. A nil list admits
// everyone; otherwise client must be in a listed network, with one exception:
// a direct loopback connection (peer is loopback and client is that same
// address, so nothing was forwarded) is always admitted. A forwarded client
// is never exempt, so a proxy relaying a client-supplied 127.0.0.1 gains
// nothing. An invalid address is refused. IPv4-mapped IPv6 matches as IPv4.
func (a *SourceAllowlist) Admits(peer, client netip.Addr) bool {
	if a == nil {
		return true
	}
	if !client.IsValid() {
		return false
	}
	client = client.WithZone("").Unmap()
	if peer.IsValid() {
		peer = peer.WithZone("").Unmap()
		if peer.IsLoopback() && peer == client {
			return true
		}
	}
	for _, p := range a.prefixes {
		if p.Contains(client) {
			return true
		}
	}
	return false
}

// zeroLengthPrefixes returns the entries with no prefix bits (0.0.0.0/0 and
// ::/0), each of which admits a whole address family.
func (a *SourceAllowlist) zeroLengthPrefixes() []netip.Prefix {
	if a == nil {
		return nil
	}
	var out []netip.Prefix
	for _, p := range a.prefixes {
		if p.Bits() == 0 {
			out = append(out, p)
		}
	}
	return out
}
