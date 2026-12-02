// SPDX-License-Identifier: MIT

package config

import (
	"net/http"
	"net/netip"
	"strings"
	"testing"
)

// FuzzParseAllowlists feeds one operator-supplied entry and one probe string,
// shaped like a request's Origin or Host value, through both allowlist
// compilers and their matchers. The entry is operator input but the probe is
// attacker input, so nothing may panic and the matchers must keep their
// boundary: an empty origin list admits no request that carries an Origin, an
// empty host list admits only the built-in single-label and IP-literal hosts,
// an accepted entry admits itself, and a probe only matches by canonical
// equality with an entry, never as a prefix or substring.
func FuzzParseAllowlists(f *testing.F) {
	f.Add("https://app.example.com", "https://app.example.com")
	f.Add("https://app.example.com", "https://app.example.com:443")
	f.Add("http://localhost:3000", "http://localhost:3000.evil.com")
	f.Add("https://app.example.com", "https://app.example.com.evil.com")
	f.Add("https://app.example.com", "null")
	f.Add("https://[::1]:8443", "https://[::1]:8443")
	f.Add("http://127.0.0.1", "http://127.1")
	f.Add("*", "https://anything.example")
	f.Add("", "")
	f.Add("app.example.com", "app.example.com:8080")
	f.Add("App.Example.COM.", "app.example.com")
	f.Add("app.example.com", "evil-app.example.com")
	f.Add("example.com", "[::1]:99999")
	f.Add("a:b", "[")
	f.Add("host\x00name", "host\x00name")
	f.Add("hôst.example", "xn--hst-sna.example")
	f.Add(strings.Repeat("a", 4096), strings.Repeat("a", 4096))
	f.Add("https://"+strings.Repeat("a.", 2048)+"com", "https://"+strings.Repeat("a.", 2048)+"com")

	f.Fuzz(func(t *testing.T, entry, probe string) {
		originRequest := func() *http.Request {
			return &http.Request{Header: http.Header{headerOrigin: {probe}}}
		}

		// Origins: an empty list is the zero-trust default.
		empty, err := ParseOriginAllowlist(nil)
		if err != nil {
			t.Fatalf("ParseOriginAllowlist(nil) failed: %v", err)
		}
		if ok, _ := empty.Admits(originRequest()); ok {
			t.Fatalf("an empty origin allowlist admitted Origin %q", probe)
		}

		origins, err := ParseOriginAllowlist([]string{entry})
		if err == nil {
			key, keyErr := canonical(entry)
			if keyErr != nil {
				t.Fatalf("ParseOriginAllowlist accepted %q but canonical rejects it: %v", entry, keyErr)
			}
			if ok, _ := origins.Admits(&http.Request{Header: http.Header{headerOrigin: {entry}}}); !ok {
				t.Fatalf("an origin allowlist built from %q does not admit that entry", entry)
			}
			if ok, _ := origins.Admits(originRequest()); ok {
				probeKey, probeErr := canonical(probe)
				if probeErr != nil || probeKey != key {
					t.Fatalf("origin allowlist [%q] admitted Origin %q (key %q, err %v)", entry, probe, probeKey, probeErr)
				}
			}
		}

		// Hosts: the built-in rules still apply with an empty list, and nothing
		// else gets in without an entry.
		emptyHosts, err := ParseHostAllowlist(nil)
		if err != nil {
			t.Fatalf("ParseHostAllowlist(nil) failed: %v", err)
		}
		if emptyHosts.Admits(probe) && probe != "" {
			host, ok := requestHost(probe)
			if !ok {
				t.Fatalf("an empty host allowlist admitted the malformed Host %q", probe)
			}
			if _, ipErr := netip.ParseAddr(host); strings.Contains(host, ".") && ipErr != nil {
				t.Fatalf("an empty host allowlist admitted the dotted name %q (Host %q)", host, probe)
			}
		}

		hosts, err := ParseHostAllowlist([]string{entry})
		if err == nil {
			if !hosts.Admits(entry) {
				t.Fatalf("a host allowlist built from %q does not admit that entry", entry)
			}
			if emptyHosts.Admits(probe) && !hosts.Admits(probe) {
				t.Fatalf("adding %q to the host allowlist stopped admitting Host %q", entry, probe)
			}
			// Past the built-in rules, a Host gets in only by canonical equality
			// with the entry, never as a prefix, suffix or substring.
			if hosts.Admits(probe) && !emptyHosts.Admits(probe) {
				want, _ := canonicalAllowedHost(entry)
				got, ok := requestHost(probe)
				if !ok || strings.ToLower(got) != want {
					t.Fatalf("host allowlist [%q] admitted Host %q (host %q, entry key %q)", entry, probe, got, want)
				}
			}
		}
	})
}
