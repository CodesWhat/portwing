// SPDX-License-Identifier: MIT

package docker

import (
	"encoding/json"
	"regexp"
	"slices"
	"sort"
	"strings"
	"testing"
	"unicode/utf8"
)

// FuzzRegistryServer feeds two arbitrary registry names, arbitrary compose
// text and an arbitrary DOCKER_AUTH_CONFIG value to the helpers that decide
// which registry a request's login belongs to. A name comes straight from the
// compose request, and a spelling these helpers disagree on is a registry the
// request's credential or the operator's own can leak to. The expected values
// come from a reference written here. The helpers may not panic and:
//
//   - normalizeRegistryServer gives the reference name (trimmed, lowercased,
//     scheme and path removed, Docker Hub aliases folded to docker.io), with no
//     slash, ASCII capital or edge whitespace, and normalizing it again changes
//     nothing;
//   - every config key registryConfigKeys derives for a name normalizes back to
//     it;
//   - registryHostSpellings returns exactly the other-case spellings of the
//     registry's host in the text, sorted, unique, the first 32 at most;
//   - withoutRegistryAuthConfig keeps every other entry in order, drops the
//     variable unless a parseable config with another registry remains, and
//     leaves exactly the auths keys of other registries;
//   - two names with different reference values share no config key, and
//     filtering one registry keeps the other's entry.
//
// The file is self-contained on purpose: ClusterFuzzLite lifts only the
// _test.go file that holds the Fuzz function into a package build.
func FuzzRegistryServer(f *testing.F) {
	const hubAuths = `{"auths":{"https://index.docker.io/v1/":{"auth":"aHVi"},"ghcr.io":{"auth":"Z2g="},"Reg.Example.com:5000":{"auth":"cmc="}}}`
	f.Add("ghcr.io", "image: GHCR.io/org/app:1\nimage: Ghcr.IO/org/db\n", hubAuths, "quay.io")
	f.Add("https://ghcr.io/v2/", "image: ghcr.io/org/app", hubAuths, "docker.io")
	f.Add("HTTP://Reg.Example.COM:5000/path", "image: REG.example.com:5000/app\nimage: Reg.Example.com/app", hubAuths, "reg.example.com")
	f.Add("docker.io", "image: Docker.IO/library/nginx\nimage: INDEX.docker.io/x\nimage: Registry-1.Docker.io/y", hubAuths, "ghcr.io")
	f.Add("https://index.docker.io/v1/", "", hubAuths, "ghcr.io")
	f.Add("registry-1.docker.io", "FROM REGISTRY-1.DOCKER.IO/alpine", hubAuths, "index.docker.io")
	f.Add("  GHCR.IO  ", "ghcr.io GHCR.IO Ghcr.io gHcR.Io", hubAuths, "ghcr.io:443")
	f.Add("localhost:5000", "image: LocalHost:5000/a\nimage: ${HOST}:${PORT}/a\nimage: LOCALHOST/a", `{"auths":{"localhost:5000":{}}}`, "localhost")
	f.Add("[::1]:5000", "image: [::1]:5000/a", `{"auths":{"[::1]:5000":{}}}`, "[::1]:5001")
	f.Add("https:// ghcr.io", "", hubAuths, "GHCR.IO/v2")
	f.Add("http://https://a", "", hubAuths, "https:")
	f.Add("", "image: x", hubAuths, "docker.io")
	f.Add("/", "/", `{}`, "https://")
	f.Add("ghcr.io", "", `{"auths":{"ghcr.io":{}}}`, "ghcr.io")
	f.Add("ghcr.io", "", `{"Auths":{"GHCR.io":{}},"credsStore":"pass","credHelpers":{"ghcr.io":"x"}}`, "index.docker.io.example")
	f.Add("ghcr.io", "", `{"auths":null}`, "ghcr.io.example")
	f.Add("ghcr.io", "", `null`, "ghcr.com")
	f.Add("ghcr.io", "", `[]`, "docker.io")
	f.Add("ghcr.io", "", `{"auths":{"ghcr.io":{}}} {}`, "quay.io")
	f.Add("ghcr.io", "", "", "registry-1.docker.io")
	f.Add("K.example", "K.example K.example k.EXAMPLE", `{"auths":{"k.example":{}}}`, "k.example:1")

	reference := func(server string) string {
		k := strings.ToLower(strings.TrimSpace(server))
		k = strings.TrimPrefix(k, "https://")
		k = strings.TrimPrefix(k, "http://")
		k, _, _ = strings.Cut(k, "/")
		switch k = strings.TrimSpace(k); k {
		case "docker.io", "index.docker.io", "registry-1.docker.io":
			return "docker.io"
		}
		return k
	}
	portSuffix := regexp.MustCompile(`(?s)^(.+)(:[0-9]+)$`)
	// referenceSpellings reads every window of text the length of a host and
	// keeps those that differ from it only in ASCII case.
	referenceSpellings := func(name, text string) []string {
		if name == "" {
			return nil
		}
		hosts := [][2]string{{name, ""}}
		if name == "docker.io" {
			hosts = [][2]string{{"docker.io", ""}, {"index.docker.io", ""}, {"registry-1.docker.io", ""}}
		} else if m := portSuffix.FindStringSubmatch(name); m != nil {
			hosts = append(hosts, [2]string{m[1], m[2]})
		}
		var found []string
		for _, h := range hosts {
			for i := 0; i+len(h[0]) <= len(text); i++ {
				window := text[i : i+len(h[0])]
				folded := []byte(window)
				for j, c := range folded {
					if c >= 'A' && c <= 'Z' {
						folded[j] = c | 0x20
					}
				}
				if string(folded) == h[0] && window != h[0] {
					found = append(found, window+h[1])
				}
			}
		}
		slices.Sort(found)
		found = slices.Compact(found)
		return found[:min(len(found), 32)]
	}

	f.Fuzz(func(t *testing.T, server, text, authConfig, other string) {
		n := normalizeRegistryServer(server)
		if want := reference(server); n != want {
			t.Fatalf("normalize(%q) = %q, want %q", server, n, want)
		}
		if strings.Contains(n, "/") {
			t.Fatalf("normalize(%q) = %q contains a slash", server, n)
		}
		if n != strings.TrimSpace(n) {
			t.Fatalf("normalize(%q) = %q keeps edge whitespace", server, n)
		}
		for i := 0; i < len(n); i++ {
			if n[i] >= 'A' && n[i] <= 'Z' {
				t.Fatalf("normalize(%q) = %q keeps an ASCII capital", server, n)
			}
		}
		if again := normalizeRegistryServer(n); again != n {
			t.Fatalf("normalize is not idempotent: %q -> %q -> %q", server, n, again)
		}

		for _, key := range registryConfigKeys(n) {
			if got := normalizeRegistryServer(key); got != n {
				t.Fatalf("config key %q for %q normalizes to %q", key, n, got)
			}
		}

		spellings := registryHostSpellings(n, []byte(text))
		if want := referenceSpellings(n, text); !slices.Equal(spellings, want) {
			t.Fatalf("spellings of %q in %q = %q, want %q", n, text, spellings, want)
		}
		for _, s := range spellings {
			if got := normalizeRegistryServer(s); got != n {
				t.Fatalf("spelling %q of %q normalizes to %q", s, n, got)
			}
		}

		// Another registry's keys and login are its own.
		different := reference(server) != reference(other)
		if different {
			keys := registryConfigKeys(n)
			for _, key := range registryConfigKeys(normalizeRegistryServer(other)) {
				if slices.Contains(keys, key) || normalizeRegistryServer(key) == n {
					t.Fatalf("config key %q of %q matches %q", key, other, server)
				}
			}
		}
		// json.Marshal rewrites invalid UTF-8, which would change the keys.
		if utf8.ValidString(server) && utf8.ValidString(other) {
			both, err := json.Marshal(map[string]any{"auths": map[string]any{server: struct{}{}, other: struct{}{}}})
			if err != nil {
				t.Fatal(err)
			}
			var kept []string
			for _, e := range withoutRegistryAuthConfig([]string{"DOCKER_AUTH_CONFIG=" + string(both)}, server) {
				op, err := parseOperatorConfig([]byte(strings.TrimPrefix(e, "DOCKER_AUTH_CONFIG=")))
				if err != nil {
					t.Fatalf("filtered config does not parse: %v", err)
				}
				for key := range op.auths {
					kept = append(kept, key)
				}
			}
			var want []string
			if different {
				want = []string{other}
			}
			if !slices.Equal(kept, want) {
				t.Fatalf("filtering %q from it and %q kept %q, want %q", server, other, kept, want)
			}
		}

		const prefix = "DOCKER_AUTH_CONFIG="
		env := []string{"A=1", prefix + authConfig, "B=2"}
		out := withoutRegistryAuthConfig(env, server)
		var rest, auth []string
		for _, e := range out {
			if strings.HasPrefix(e, prefix) {
				auth = append(auth, strings.TrimPrefix(e, prefix))
			} else {
				rest = append(rest, e)
			}
		}
		if !slices.Equal(rest, []string{"A=1", "B=2"}) {
			t.Fatalf("other entries changed: %q", rest)
		}

		op, err := parseOperatorConfig([]byte(authConfig))
		var wantKeys []string
		if err == nil {
			for key := range op.auths {
				if reference(key) != reference(server) {
					wantKeys = append(wantKeys, key)
				}
			}
		}
		if err != nil || len(wantKeys) == 0 {
			if len(auth) != 0 {
				t.Fatalf("kept DOCKER_AUTH_CONFIG %q though nothing else remains (parse err %v)", auth, err)
			}
			return
		}
		if len(auth) != 1 {
			t.Fatalf("got %d DOCKER_AUTH_CONFIG entries, want 1", len(auth))
		}
		kept, err := parseOperatorConfig([]byte(auth[0]))
		if err != nil {
			t.Fatalf("filtered config does not parse: %v", err)
		}
		var gotKeys []string
		for key := range kept.auths {
			gotKeys = append(gotKeys, key)
		}
		sort.Strings(gotKeys)
		sort.Strings(wantKeys)
		if !slices.Equal(gotKeys, wantKeys) {
			t.Fatalf("auths keys after filtering %q = %q, want %q", n, gotKeys, wantKeys)
		}
	})
}
