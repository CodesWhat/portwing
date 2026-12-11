// SPDX-License-Identifier: MIT

package config

import (
	"fmt"
	"net"
	"net/http"
	"reflect"
	"strings"
	"testing"
)

// splitOriginFuzzEntries turns one fuzz string into an ALLOWED_ORIGINS style entry
// list. Commas separate entries, so comma runs and empty fields reach the parser
// as empty entries.
func splitOriginFuzzEntries(raw string) []string {
	return strings.Split(raw, ",")
}

// originFuzzRequest is a request carrying one Origin header value.
func originFuzzRequest(origin string) *http.Request {
	return &http.Request{Header: http.Header{headerOrigin: {origin}}}
}

// FuzzParseOriginAllowlist feeds arbitrary comma-separated entry lists through
// ParseOriginAllowlist and the Admits matcher the server uses. Nothing may
// panic, the same input must give the same list and the same error, the list
// is accepted exactly when every entry passes canonical, a refusal names the
// first bad entry, and an accepted entry is admitted in its canonical form, in
// an uppercase-scheme form and in the form with the default port left off,
// while the same origin with a trailing slash is not.
func FuzzParseOriginAllowlist(f *testing.F) {
	f.Add("https://app.example.com")
	f.Add("https://app.example.com:443")
	f.Add("http://app.example.com:80")
	f.Add("http://localhost:3000")
	f.Add("HTTPS://App.Example.COM")
	f.Add("https://app.example.com,http://localhost:3000")
	f.Add("https://app.example.com/")
	f.Add("https://app.example.com/path")
	f.Add("https://app.example.com.")
	f.Add("https://app.example.com:")
	f.Add("https://app.example.com:0")
	f.Add("https://app.example.com:65536")
	f.Add("https://[::1]")
	f.Add("https://[::1]:8443")
	f.Add("https://[::FFFF:7F00:1]:8443")
	f.Add("https://[::ffff:127.0.0.1]")
	f.Add("http://127.0.0.1")
	f.Add("http://127.1")
	f.Add("https://*.example.com")
	f.Add("*")
	f.Add("null")
	f.Add("ftp://app.example.com")
	f.Add("app.example.com")
	f.Add("//app.example.com")
	f.Add("https://user@app.example.com")
	f.Add("https://xn--hst-sna.example")
	f.Add("https://hôst.example")
	f.Add("")
	f.Add(" ")
	f.Add(",")
	f.Add(",,,")
	f.Add("https://app.example.com,,https://other.example.org")
	f.Add("https://app.example.com, https://other.example.org")
	f.Add("https://" + strings.Repeat("a", 4096))
	f.Add("https://" + strings.Repeat("a.", 2048) + "com")
	f.Add(strings.Repeat("https://app.example.com,", 512))

	f.Fuzz(func(t *testing.T, raw string) {
		entries := splitOriginFuzzEntries(raw)

		list, err := ParseOriginAllowlist(entries)
		again, againErr := ParseOriginAllowlist(entries)
		if (err == nil) != (againErr == nil) || (err != nil && err.Error() != againErr.Error()) {
			t.Fatalf("ParseOriginAllowlist(%q) is not deterministic: %v then %v", entries, err, againErr)
		}
		if !reflect.DeepEqual(list, again) {
			t.Fatalf("ParseOriginAllowlist(%q) built different lists on two runs", entries)
		}

		var firstBad string
		var modelErr bool
		for _, entry := range entries {
			if _, cerr := canonical(entry); cerr != nil {
				firstBad, modelErr = entry, true
				break
			}
		}
		if modelErr != (err != nil) {
			t.Fatalf("ParseOriginAllowlist(%q) error = %v, but the per-entry check says bad = %v", entries, err, modelErr)
		}
		if err != nil {
			if list != nil {
				t.Fatalf("ParseOriginAllowlist(%q) returned a list alongside error %v", entries, err)
			}
			if want := fmt.Sprintf("invalid origin %q", firstBad); !strings.Contains(err.Error(), want) {
				t.Fatalf("error %q does not name the first bad entry (%s)", err, want)
			}
			return
		}
		if list == nil {
			t.Fatalf("ParseOriginAllowlist(%q) returned a nil list and no error", entries)
		}

		for _, entry := range entries {
			key, cerr := canonical(entry)
			if cerr != nil {
				t.Fatalf("accepted entry %q does not canonicalise: %v", entry, cerr)
			}
			scheme, rest, ok := strings.Cut(key, "://")
			if !ok || (scheme != "http" && scheme != "https") || rest != strings.ToLower(rest) {
				t.Fatalf("entry %q canonicalised to %q, which is not a lowercase http(s) origin", entry, key)
			}
			host, port, splitErr := net.SplitHostPort(rest)
			if splitErr != nil || host == "" || port == "" {
				t.Fatalf("canonical origin %q has no host and port: %v", key, splitErr)
			}
			if !list.contains(key) {
				t.Fatalf("list built from %q is missing the canonical origin %q", entries, key)
			}

			bare := host
			if strings.Contains(host, ":") {
				bare = "[" + host + "]"
			}
			variants := []string{entry, key, strings.ToUpper(scheme) + "://" + rest}
			if port == defaultPort(scheme) {
				variants = append(variants, scheme+"://"+bare)
			}
			for _, origin := range variants {
				if ok, _ := list.Admits(originFuzzRequest(origin)); !ok {
					t.Fatalf("list built from %q does not admit Origin %q for canonical origin %q", entries, origin, key)
				}
			}
			if ok, _ := list.Admits(originFuzzRequest(key + "/")); ok {
				t.Fatalf("list built from %q admitted Origin %q with a trailing slash", entries, key+"/")
			}
		}

		// A request with no Origin is never touched by the list.
		if ok, offending := list.Admits(&http.Request{Header: http.Header{}}); !ok || offending != "" {
			t.Fatalf("list built from %q refused a request with no Origin", entries)
		}
	})
}
