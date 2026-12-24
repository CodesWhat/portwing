// SPDX-License-Identifier: MIT

package docker

import (
	"math/rand/v2"
	"strings"
	"testing"
)

// isExecBySixChecks is IsExec as the six separate route checks, the form the
// resource switch replaced.
func isExecBySixChecks(r Route) bool {
	return r.Is("containers", "exec") ||
		r.Is("exec", "start") ||
		r.Is("exec", "resize") ||
		r.Is("exec", "json") ||
		r.Is("containers", "attach") ||
		r.Is("containers", "attach/ws")
}

func TestRouteIsExecMatchesTheSixChecks(t *testing.T) {
	t.Parallel()
	parts := []string{"", "v1.44", "v5.0.0-dev", "containers", "exec", "images", "abc", "a/b", "start", "resize", "json", "attach", "ws", "logs", ".", "..", "libpod"}
	rng := rand.New(rand.NewPCG(7, 11))
	for i := 0; i < 20000; i++ {
		n := rng.IntN(6)
		var b strings.Builder
		for j := 0; j < n; j++ {
			b.WriteByte('/')
			b.WriteString(parts[rng.IntN(len(parts))])
		}
		path := b.String()
		r := RouteFromDecoded(path)
		if got, want := r.IsExec(), isExecBySixChecks(r); got != want {
			t.Fatalf("IsExec(%q) = %v, the six checks say %v", path, got, want)
		}
	}
	for _, path := range []string{
		"/containers/x/exec", "/exec/x/start", "/exec/x/resize", "/exec/x/json",
		"/containers/x/attach", "/containers/x/attach/ws", "/v1.44/containers/a/b/attach/ws",
	} {
		if !RouteFromDecoded(path).IsExec() {
			t.Errorf("IsExec(%q) = false, want true", path)
		}
	}
}

// uncleanBySplit is UncleanPath as it was written with strings.SplitSeq.
func uncleanBySplit(path string) bool {
	if path == "" || path == "/" {
		return false
	}
	rest := strings.TrimPrefix(path, "/")
	rest = strings.TrimSuffix(rest, "/")
	if rest == "" {
		return true
	}
	for seg := range strings.SplitSeq(rest, "/") {
		if seg == "" || seg == "." || seg == ".." {
			return true
		}
	}
	return false
}

func TestUncleanPathMatchesTheSplitWalk(t *testing.T) {
	t.Parallel()
	for _, path := range []string{"", "/", "//", "/a", "/a/", "/a//b", "/./a", "/a/..", "/a/../b", "/a/./", "/..", "/.a", "/a.b/c", "/...", "a", "a/b", "/a/b/c/", "///", "/a///"} {
		if got, want := UncleanPath(path), uncleanBySplit(path); got != want {
			t.Errorf("UncleanPath(%q) = %v, want %v", path, got, want)
		}
	}
	alphabet := []string{"/", "/", ".", "..", "a", "bc", "%", "é"}
	rng := rand.New(rand.NewPCG(3, 5))
	for i := 0; i < 20000; i++ {
		var b strings.Builder
		for j := rng.IntN(10); j > 0; j-- {
			b.WriteString(alphabet[rng.IntN(len(alphabet))])
		}
		path := b.String()
		if got, want := UncleanPath(path), uncleanBySplit(path); got != want {
			t.Fatalf("UncleanPath(%q) = %v, want %v", path, got, want)
		}
	}
}
