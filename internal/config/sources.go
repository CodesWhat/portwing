// SPDX-License-Identifier: MIT

package config

import (
	"errors"
	"fmt"
	"net/netip"
	"strings"
)

// SourceAllowlist is the set of client networks ALLOWED_CIDRS admits. A nil
// list, and one parsed from no entries, restricts nothing. Loopback is always
// admitted so the image health check and local probes keep working.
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
	if p.Addr().Zone() != "" {
		return netip.Prefix{}, errors.New("zones are not allowed")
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

// Admits reports whether addr may reach the listener. A nil list admits every
// address; otherwise loopback and the listed networks are admitted and
// everything else, including an invalid address, is refused. An IPv4-mapped
// IPv6 address is matched as IPv4.
func (a *SourceAllowlist) Admits(addr netip.Addr) bool {
	if a == nil {
		return true
	}
	if !addr.IsValid() {
		return false
	}
	addr = addr.WithZone("").Unmap()
	if addr.IsLoopback() {
		return true
	}
	for _, p := range a.prefixes {
		if p.Contains(addr) {
			return true
		}
	}
	return false
}
