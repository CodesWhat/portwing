// SPDX-License-Identifier: MIT

package docker

import "testing"

// COMPOSE-GUARD-FOLLOWUP: three build inputs the guard read differently from
// Compose and Buildx. The Landlock job proves the kernel refuses each file read
// on its own (the cwd_dockerfile_remote_context, oci_tag_suffix and cache_to
// routes in internal/integration); these keep the guard in step for hosts
// without the sandbox.
func TestGuardReadsBuildInputsTheWayBuildxDoes(t *testing.T) {
	const remote = "services:\n  web:\n    build:\n      context: https://example.com/team/repo.git\n"
	const ctxDot = "services:\n  web:\n    build:\n      context: .\n"
	link := map[string]string{"link": "%OUT%"}
	runGuardCases(t, []guardCase{
		// A remote primary context leaves a cwd:// Dockerfile for Buildx to read
		// from the working directory.
		{name: "remote context, cwd dockerfile outside", compose: remote + "      dockerfile: cwd://%OUT%/secret.env\n", want: `build.dockerfile of service "web"`},
		{name: "remote context, cwd dockerfile dotdot", compose: remote + "      dockerfile: cwd://../../outside/Dockerfile\n", want: `build.dockerfile of service "web"`},
		{name: "remote context, cwd dockerfile through a symlink", compose: remote + "      dockerfile: cwd://link/secret.env\n", links: link, want: `build.dockerfile of service "web"`},
		{name: "remote context, cwd dockerfile inside", compose: remote + "      dockerfile: cwd://sub/Dockerfile\n"},
		// With a local context Compose joins the prefix onto the context path.
		{name: "local context, cwd dockerfile inside", compose: ctxDot + "      dockerfile: cwd://sub/Dockerfile\n"},

		// Buildx strips whatever follows the last colon when any part of it looks
		// like a tag, so the directory it opens is the shorter one.
		{name: "oci-layout tag with punctuation hides a symlink", compose: ctxDot + "      additional_contexts:\n        x: \"oci-layout://./link:v1!\"\n", links: link, want: `build.additional_contexts of service "web"`},
		{name: "oci-layout tag with a space hides a symlink", compose: ctxDot + "      additional_contexts:\n        x: \"oci-layout://./link:two words\"\n", links: link, want: `build.additional_contexts of service "web"`},
		{name: "oci-layout tag with punctuation inside", compose: ctxDot + "      additional_contexts:\n        x: \"oci-layout://./layout:v1!\"\n"},

		// Buildx keeps a space-prefixed attribute name as a different attribute, so
		// a later " type" doesn't replace the real backend.
		{name: "cache_to local with a shadowing type", compose: ctxDot + "      cache_to:\n        - \"type=local,dest=%OUT%/cache, type=registry\"\n", want: `build.cache_to of service "web"`},
		{name: "cache_from local with a shadowing type", compose: ctxDot + "      cache_from:\n        - \"type=local,src=%OUT%/cache, type=registry\"\n", want: `build.cache_from of service "web"`},
		{name: "cache_to local with a repeated empty dest", compose: ctxDot + "      cache_to:\n        - \"type=local,dest=%OUT%/cache,dest=\"\n", want: `build.cache_to of service "web"`},
	})
}

func TestOCILayoutPathMatchesBuildxTagAndDigestStripping(t *testing.T) {
	for _, tc := range []struct{ in, want string }{
		{"/lay:v1!", "/lay"},
		{"/lay:v1 x", "/lay"},
		{"/lay@" + mutDigest + "!", "/lay"},
		{"/lay:!!!", "/lay:!!!"},
		{"/lay:v1", "/lay"},
	} {
		if got := ociLayoutPath(tc.in); got != tc.want {
			t.Errorf("ociLayoutPath(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestLocalCacheEntryKeepsEveryTypeAttribute(t *testing.T) {
	for _, tc := range []struct {
		entry, attr string
		want        bool
	}{
		{"type=local,dest=/x, type=registry", "dest", true},
		{"type=local,src=/x, TYPE=inline", "src", true},
		{"type=local,dest=/x,dest=", "dest", true},
		{"type=registry,ref=r/x:1", "dest", false},
		{"type=local,dest=", "dest", false},
	} {
		if got := localCacheEntry(tc.entry, tc.attr); got != tc.want {
			t.Errorf("localCacheEntry(%q, %q) = %v, want %v", tc.entry, tc.attr, got, tc.want)
		}
	}
}
