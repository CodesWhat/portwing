// SPDX-License-Identifier: MIT

package config

import (
	"fmt"
	"reflect"
	"strings"
	"testing"
)

// splitHostFuzzEntries turns one fuzz string into an ALLOWED_HOSTS style entry
// list. Commas separate entries, so comma runs and empty fields reach the parser
// as empty entries.
func splitHostFuzzEntries(raw string) []string {
	return strings.Split(raw, ",")
}

// FuzzParseHostAllowlist feeds arbitrary comma-separated entry lists through
// ParseHostAllowlist and the Admits matcher the server uses. Nothing may
// panic, the same input must give the same list and the same error, the list
// is accepted exactly when every entry passes canonicalAllowedHost, a refusal
// names the first bad entry, and an accepted entry is admitted by Admits in
// the forms a browser sends it: as written, uppercased, with a port and with
// a trailing dot.
func FuzzParseHostAllowlist(f *testing.F) {
	f.Add("app.example.com")
	f.Add("app.example.com,other.example.org")
	f.Add("App.Example.COM")
	f.Add("app.example.com.")
	f.Add("app.example.com..")
	f.Add("app.example.com:8080")
	f.Add("[::1]")
	f.Add("[::1]:8443")
	f.Add("::1")
	f.Add("127.0.0.1")
	f.Add("127.0.0.1:80")
	f.Add("*")
	f.Add("*.example.com")
	f.Add("xn--hst-sna.example")
	f.Add("hôst.example")
	f.Add("https://app.example.com")
	f.Add("app.example.com/path")
	f.Add("user@app.example.com")
	f.Add("")
	f.Add(" ")
	f.Add("\t")
	f.Add(",")
	f.Add(",,,")
	f.Add("app.example.com,,other.example.org")
	f.Add("app.example.com, other.example.org")
	f.Add(".")
	f.Add("a_b.example")
	f.Add("localhost")
	f.Add(strings.Repeat("a", 4096))
	f.Add(strings.Repeat("a.", 2048) + "com")
	f.Add(strings.Repeat("host.example,", 512))

	f.Fuzz(func(t *testing.T, raw string) {
		entries := splitHostFuzzEntries(raw)

		list, err := ParseHostAllowlist(entries)
		again, againErr := ParseHostAllowlist(entries)
		if (err == nil) != (againErr == nil) || (err != nil && err.Error() != againErr.Error()) {
			t.Fatalf("ParseHostAllowlist(%q) is not deterministic: %v then %v", entries, err, againErr)
		}
		if !reflect.DeepEqual(list, again) {
			t.Fatalf("ParseHostAllowlist(%q) built different lists on two runs", entries)
		}

		// The model: accepted exactly when every entry canonicalises.
		var firstBad string
		var modelErr bool
		for _, entry := range entries {
			if _, cerr := canonicalAllowedHost(entry); cerr != nil {
				firstBad, modelErr = entry, true
				break
			}
		}
		if modelErr != (err != nil) {
			t.Fatalf("ParseHostAllowlist(%q) error = %v, but the per-entry check says bad = %v", entries, err, modelErr)
		}
		if err != nil {
			if list != nil {
				t.Fatalf("ParseHostAllowlist(%q) returned a list alongside error %v", entries, err)
			}
			if want := fmt.Sprintf("invalid host %q", firstBad); !strings.Contains(err.Error(), want) {
				t.Fatalf("error %q does not name the first bad entry (%s)", err, want)
			}
			return
		}
		if list == nil {
			t.Fatalf("ParseHostAllowlist(%q) returned a nil list and no error", entries)
		}

		for _, entry := range entries {
			want, cerr := canonicalAllowedHost(entry)
			if cerr != nil {
				t.Fatalf("accepted entry %q does not canonicalise: %v", entry, cerr)
			}
			if want == "" || want != strings.ToLower(want) || strings.ContainsAny(want, ":/?#@ \t*") {
				t.Fatalf("entry %q canonicalised to %q, which is not a bare lowercase hostname", entry, want)
			}
			if !list.contains(want) {
				t.Fatalf("list built from %q is missing the canonical host %q", entries, want)
			}
			if !list.Admits(entry) {
				t.Fatalf("list built from %q does not admit its entry %q", entries, entry)
			}
			// One trailing dot is stripped from a request Host, so a name that
			// itself ends in a dot (an entry written with two) is only reachable
			// as written, and the variants below apply to the rest.
			if strings.HasSuffix(want, ".") {
				continue
			}
			for _, host := range []string{want, strings.ToUpper(want), want + ".", want + ":8080", strings.ToUpper(want) + ".:443"} {
				if !list.Admits(host) {
					t.Fatalf("list built from %q does not admit Host %q for canonical host %q", entries, host, want)
				}
			}
		}

		// An empty Host is always admitted, and the built-in single-label rule
		// holds whatever the list holds.
		if !list.Admits("") || !list.Admits("localhost") || !list.Admits("localhost:8080") {
			t.Fatalf("list built from %q refused an empty Host or localhost", entries)
		}
	})
}
