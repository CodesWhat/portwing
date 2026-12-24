// SPDX-License-Identifier: MIT

package docker

import (
	"slices"
	"sort"
	"strings"
	"testing"
)

// FuzzRegistryServer feeds an arbitrary registry name, arbitrary compose text
// and an arbitrary DOCKER_AUTH_CONFIG value to the helpers that decide which
// registry a request's login belongs to. The name comes straight from the
// compose request, and a spelling these helpers disagree on is a registry the
// request's credential or the operator's own can leak to. The helpers may not
// panic and:
//
//   - normalizeRegistryServer returns a name with no slash, no ASCII capital
//     and no edge whitespace, and normalizing it again changes nothing, since
//     withoutRegistryAuthConfig normalizes a value that is already normalized;
//   - every config key registryConfigKeys derives for a normalized name
//     normalizes back to it;
//   - every other-case spelling registryHostSpellings finds is bounded, sorted,
//     unique, not byte-equal to the name it spells, and normalizes back to the
//     supplied registry;
//   - withoutRegistryAuthConfig keeps every other entry in order, drops the
//     variable unless a parseable config with another registry remains, and
//     leaves exactly the auths keys that do not normalize to the supplied
//     registry.
//
// The file is self-contained on purpose: ClusterFuzzLite lifts only the
// _test.go file that holds the Fuzz function into a package build.
func FuzzRegistryServer(f *testing.F) {
	const hubAuths = `{"auths":{"https://index.docker.io/v1/":{"auth":"aHVi"},"ghcr.io":{"auth":"Z2g="},"Reg.Example.com:5000":{"auth":"cmc="}}}`
	f.Add("ghcr.io", "image: GHCR.io/org/app:1\nimage: Ghcr.IO/org/db\n", hubAuths)
	f.Add("https://ghcr.io/v2/", "image: ghcr.io/org/app", hubAuths)
	f.Add("HTTP://Reg.Example.COM:5000/path", "image: REG.example.com:5000/app\nimage: Reg.Example.com/app", hubAuths)
	f.Add("docker.io", "image: Docker.IO/library/nginx\nimage: INDEX.docker.io/x\nimage: Registry-1.Docker.io/y", hubAuths)
	f.Add("https://index.docker.io/v1/", "", hubAuths)
	f.Add("registry-1.docker.io", "FROM REGISTRY-1.DOCKER.IO/alpine", hubAuths)
	f.Add("  GHCR.IO  ", "ghcr.io GHCR.IO Ghcr.io gHcR.Io", hubAuths)
	f.Add("localhost:5000", "image: LocalHost:5000/a\nimage: ${HOST}:${PORT}/a\nimage: LOCALHOST/a", `{"auths":{"localhost:5000":{}}}`)
	f.Add("[::1]:5000", "image: [::1]:5000/a", `{"auths":{"[::1]:5000":{}}}`)
	f.Add("https:// ghcr.io", "", hubAuths)
	f.Add("http://https://a", "", hubAuths)
	f.Add("", "image: x", hubAuths)
	f.Add("/", "/", `{}`)
	f.Add("ghcr.io", "", `{"auths":{"ghcr.io":{}}}`)
	f.Add("ghcr.io", "", `{"Auths":{"GHCR.io":{}},"credsStore":"pass","credHelpers":{"ghcr.io":"x"}}`)
	f.Add("ghcr.io", "", `{"auths":null}`)
	f.Add("ghcr.io", "", `null`)
	f.Add("ghcr.io", "", `[]`)
	f.Add("ghcr.io", "", `{"auths":{"ghcr.io":{}}} {}`)
	f.Add("ghcr.io", "", "")
	f.Add("K.example", "K.example K.example k.EXAMPLE", `{"auths":{"k.example":{}}}`)

	f.Fuzz(func(t *testing.T, server, text, authConfig string) {
		n := normalizeRegistryServer(server)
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
		if len(spellings) > maxRegistryHostSpellings {
			t.Fatalf("%d spellings, cap is %d", len(spellings), maxRegistryHostSpellings)
		}
		if !sort.StringsAreSorted(spellings) {
			t.Fatalf("spellings not sorted: %q", spellings)
		}
		exact := []string{n}
		if n == "docker.io" {
			exact = []string{"docker.io", "index.docker.io", "registry-1.docker.io"}
		} else if host, port, ok := splitRegistryPort(n); ok {
			exact = append(exact, host+":"+port)
		}
		for i, s := range spellings {
			if i > 0 && spellings[i-1] == s {
				t.Fatalf("duplicate spelling %q", s)
			}
			if slices.Contains(exact, s) {
				t.Fatalf("spelling %q is byte-equal to a name it should differ from", s)
			}
			if got := normalizeRegistryServer(s); got != n {
				t.Fatalf("spelling %q of %q normalizes to %q", s, n, got)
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
				if normalizeRegistryServer(key) != n {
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
