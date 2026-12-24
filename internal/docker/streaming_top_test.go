// SPDX-License-Identifier: MIT

package docker

import (
	"net/http"
	"testing"
)

// Podman's Docker-compatible top streams forever unless stream reads as false, so
// that has to be classified as a stream; a plain top must not be.
func TestIsStreamingRequestContainerTop(t *testing.T) {
	t.Parallel()
	const top = "/containers/abc/top"
	tests := []struct {
		name, method, target string
		want                 bool
	}{
		{"no query", http.MethodGet, top, false},
		{"empty query", http.MethodGet, top + "?", false},
		{"true", http.MethodGet, top + "?stream=true", true},
		{"one", http.MethodGet, top + "?stream=1", true},
		{"mixed case value", http.MethodGet, top + "?stream=tRuE", true},
		{"on", http.MethodGet, top + "?stream=on", true},
		{"yes", http.MethodGet, top + "?stream=yes", true},
		{"two", http.MethodGet, top + "?stream=2", true},
		{"off is not a false value", http.MethodGet, top + "?stream=off", true},
		{"f is not a false value", http.MethodGet, top + "?stream=f", true},
		{"padded value", http.MethodGet, top + "?stream=+true+", true},
		{"encoded value", http.MethodGet, top + "?stream=%74rue", true},
		{"long s does not spell false", http.MethodGet, top + "?stream=fal%C5%BFe", true},
		{"false", http.MethodGet, top + "?stream=false", false},
		{"upper FALSE", http.MethodGet, top + "?stream=FALSE", false},
		{"zero", http.MethodGet, top + "?stream=0", false},
		{"no", http.MethodGet, top + "?stream=No", false},
		{"none", http.MethodGet, top + "?stream=NONE", false},
		{"padded false", http.MethodGet, top + "?stream=%09false%20", false},
		{"only space", http.MethodGet, top + "?stream=+", false},
		{"empty value", http.MethodGet, top + "?stream=", false},
		{"bare key", http.MethodGet, top + "?stream", false},
		{"bad value escape", http.MethodGet, top + "?stream=%zz", false},
		{"bad key escape", http.MethodGet, top + "?%zz=true", false},
		{"upper key", http.MethodGet, top + "?STREAM=true", true},
		{"mixed case key", http.MethodGet, top + "?StReAm=1", true},
		{"long s folds to s", http.MethodGet, top + "?%C5%BFtream=true", true},
		{"encoded key", http.MethodGet, top + "?%73tream=true", true},
		{"encoded upper key", http.MethodGet, top + "?%53TREAM=true", true},
		{"other key", http.MethodGet, top + "?streams=true", false},
		{"padded key", http.MethodGet, top + "?+stream=true", false},
		{"encoded ampersand stays in the value", http.MethodGet, top + "?a=%26stream=true", false},
		{"after other params", http.MethodGet, top + "?ps_args=aux&delay=2&stream=true", true},
		{"false then true", http.MethodGet, top + "?stream=false&stream=true", true},
		{"true then false", http.MethodGet, top + "?stream=true&stream=false", true},
		{"two cases disagree", http.MethodGet, top + "?stream=false&Stream=true", true},
		{"all false", http.MethodGet, top + "?stream=false&Stream=0", false},
		{"semicolon pair is dropped", http.MethodGet, top + "?x=1;stream=true", false},
		{"pair after a semicolon pair", http.MethodGet, top + "?x=1;y&stream=true", true},
		{"past the parameter limit of url.ParseQuery", http.MethodGet, top + "?" + manyParams(10001) + "stream=true", true},
		{"versioned", http.MethodGet, "/v1.47" + top + "?stream=true", true},
		{"podman version", http.MethodGet, "/v5.0.0-dev" + top + "?stream=true", true},
		{"slash name", http.MethodGet, "/v1.47/containers/web/db/top?stream=true", true},
		{"encoded action", http.MethodGet, "/containers/abc/%74op?stream=true", true},
		{"HEAD", http.MethodHead, top + "?stream=true", false},
		{"POST", http.MethodPost, top + "?stream=true", false},
		{"lower case method", "get", top + "?stream=true", false},
		{"no name", http.MethodGet, "/containers/top?stream=true", false},
		{"trailing slash", http.MethodGet, top + "/?stream=true", false},
		{"inspect of a container named top", http.MethodGet, "/containers/top/json?stream=true", false},
		{"volume named top", http.MethodGet, "/volumes/top?stream=true", false},
	}
	for _, tc := range tests {
		if got := IsStreamingRequest(tc.method, tc.target); got != tc.want {
			t.Errorf("%s: IsStreamingRequest(%s, %.80q) = %v, want %v", tc.name, tc.method, tc.target, got, tc.want)
		}
	}
	if IsStreamingPath(top) {
		t.Errorf("IsStreamingPath(%q) = true: top is only a stream by its query", top)
	}
}

// Stats streams by default. It is a single read only when the exact "stream"
// key is there, which is all Docker reads, and nothing Podman reads as stream is
// true.
func TestIsStreamingRequestContainerStatsQuery(t *testing.T) {
	t.Parallel()
	const stats = "/v1.47/containers/abc/stats"
	tests := []struct {
		query string
		want  bool
	}{
		{"", true},
		{"stream=true", true},
		{"stream=yes", true},
		{"stream=2", true},
		{"stream=fal%C5%BFe", true},
		{"stream=false", false},
		{"stream=false&one-shot=true", false},
		{"%73tream=0", false},
		{"stream=%20FaLsE%20", false},
		{"stream", false},
		{"stream=false&Stream=false", false},
		{"Stream=0&stream=none", false},
		{"Stream=false", true},
		{"STREAM=0&one-shot=true", true},
		{"stream=false&stream=true", true},
		{"stream=true&stream=false", true},
		{"stream=false&Stream=true", true},
		{"Stream=1&stream=false", true},
		{"stream=false&%C5%BFtream=true", true},
		// Pairs url.ParseQuery drops are dropped here too.
		{"stream=false;x=1", true},
		{"stream=%zz", true},
		{"stream=false&Stream=true;", false},
		{"stream=false&Stream=%zz", false},
		// Past the parameter limit a daemon reads nothing, so it streams.
		{"stream=false&" + manyParams(9998) + "b=1", false},
		{"stream=false&" + manyParams(9999) + "b=1", true},
	}
	for _, tc := range tests {
		if got := IsStreamingRequest(http.MethodGet, stats+"?"+tc.query); got != tc.want {
			t.Errorf("IsStreamingRequest(GET, stats?%.80q) = %v, want %v", tc.query, got, tc.want)
		}
	}
}

// Podman reads stats on a container named "libpod" with its libpod decoder,
// which ignores an empty stream value and so streams. Every other value it
// accepts as false stays a single read, and the rest it answers 400.
func TestIsStreamingRequestStatsOnContainerNamedLibpod(t *testing.T) {
	t.Parallel()
	tests := []struct {
		target string
		want   bool
	}{
		{"/containers/libpod/stats?stream=", true},
		{"/containers/libpod/stats?stream", true},
		{"/containers/libpod/stats?stream=false&stream=", true},
		{"/containers/LibPod/stats?stream=", true},
		{"/containers/%6Cibpod/stats?stream=", true},
		{"/v1.47/containers/libpod/stats?stream=", true},
		{"/containers/libpod/stats?stream=false", false},
		{"/containers/libpod/stats?stream=FALSE&one-shot=true", false},
		{"/containers/libpod/stats?stream=0", false},
		{"/containers/libpod/stats?stream=no", false},
		{"/containers/libpod/stats?stream=+", false},
		{"/containers/libpods/stats?stream=", false},
		{"/containers/abc/stats?stream=", false},
		{"/containers/abc/stats?stream", false},
		{"/containers/libpod/top?stream=", false},
	}
	for _, tc := range tests {
		if got := IsStreamingRequest(http.MethodGet, tc.target); got != tc.want {
			t.Errorf("IsStreamingRequest(GET, %q) = %v, want %v", tc.target, got, tc.want)
		}
	}
}

func manyParams(n int) string {
	b := make([]byte, 0, 4*n)
	for range n {
		b = append(b, "a=1&"...)
	}
	return string(b)
}

func TestStreamQueryClassificationDoesNotAllocate(t *testing.T) {
	for _, target := range []string{
		"/v1.47/containers/abc/top",
		"/v1.47/containers/abc/top?stream=true",
		"/v1.47/containers/abc/top?ps_args=aux&stream=NONE",
		"/v1.47/containers/abc/stats?stream=FALSE&one-shot=true",
		"/v1.47/containers/abc/stats?stream=true",
		"/containers/libpod/stats?stream=",
	} {
		if n := testing.AllocsPerRun(100, func() { _ = IsStreamingRequest(http.MethodGet, target) }); n != 0 {
			t.Errorf("IsStreamingRequest(%q) allocates %v times, want 0", target, n)
		}
	}
}
