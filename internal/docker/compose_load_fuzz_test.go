// SPDX-License-Identifier: MIT

package docker

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The request is read by the confined child and the response by the agent, so
// neither side may trust the other's bytes. This file holds both targets. It is
// self-contained on purpose: ClusterFuzzLite lifts only the _test.go file that
// holds the Fuzz function into a package build.

// FuzzComposeLoadRequest feeds arbitrary bytes to the decoder of the request
// `portwing compose-load` reads from stdin. Every path the loader builds starts
// from StacksDir and StackDir, so an accepted request has an absolute StacksDir
// and a StackDir that is set. Nothing may panic.
func FuzzComposeLoadRequest(f *testing.F) {
	f.Fuzz(func(t *testing.T, data []byte) {
		req, err := decodeComposeLoadRequest(bytes.NewReader(data))
		if err != nil {
			return
		}
		if !filepath.IsAbs(req.StacksDir) {
			t.Fatalf("accepted a relative stacksDir %q\ninput: %q", req.StacksDir, data)
		}
		if req.StackDir == "" {
			t.Fatalf("accepted an empty stackDir\ninput: %q", data)
		}
	})
}

// loadFuzzMarker in a fuzzed response is replaced with the stack directory the
// target validates against, JSON-escaped, so a seed can name a path inside it
// without the fuzzer having to guess a temporary directory.
const loadFuzzMarker = "@STACK@"

// FuzzComposeLoadResponse feeds arbitrary bytes through the agent's side of the
// load: parse the child's response, then validate its plan against the stack
// directory. The child runs the stack's include and extends targets, so its
// output is untrusted. An accepted plan has the stack directory as its project
// directory, at least one compose file, and every file and env file an
// absolute, clean path that stays inside the stack directory once symlinks are
// followed, a dangling one included. A parsed response keeps its final flag.
// Nothing may panic.
//
// The stack directory holds a symlink to a sibling directory, a dangling one
// that points at it, and one that stays inside, so the cases that matter have
// something to reach.
func FuzzComposeLoadResponse(f *testing.F) {
	base, err := filepath.EvalSymlinks(f.TempDir())
	if err != nil {
		f.Fatal(err)
	}
	stack := filepath.Join(base, "stacks", "app")
	outside := filepath.Join(base, "outside")
	for _, dir := range []string{filepath.Join(stack, "inner"), outside} {
		if err := os.MkdirAll(dir, 0o750); err != nil {
			f.Fatal(err)
		}
	}
	for path, content := range map[string]string{
		filepath.Join(stack, "compose.yaml"):         "services: {}\n",
		filepath.Join(stack, "inner", "extra.yaml"):  "services: {}\n",
		filepath.Join(stack, ".env.drydock"):         "A=1\n",
		filepath.Join(outside, "secret.env"):         "SECRET=1\n",
		filepath.Join(outside, "compose.yaml"):       "services: {}\n",
		filepath.Join(base, "stacks", "sibling.yml"): "services: {}\n",
	} {
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			f.Fatal(err)
		}
	}
	for name, target := range map[string]string{
		"escape":   outside,
		"dangling": filepath.Join(outside, "missing.yaml"),
		"inlink":   filepath.Join(stack, "inner"),
	} {
		if err := os.Symlink(target, filepath.Join(stack, name)); err != nil {
			f.Skipf("symlinks are not available: %v", err)
		}
	}
	quoted, err := json.Marshal(stack)
	if err != nil {
		f.Fatal(err)
	}
	escapedStack := bytes.Trim(quoted, `"`)
	// guardConfined hands the validator the pinned stack directory, so this
	// does too: on Linux the files are then judged through the descriptor.
	pinned, err := os.Open(stack)
	if err != nil {
		f.Fatal(err)
	}
	f.Cleanup(func() { _ = pinned.Close() })

	f.Fuzz(func(t *testing.T, data []byte, nameFailed bool) {
		data = bytes.ReplaceAll(data, []byte(loadFuzzMarker), escapedStack)
		resp, err := parseComposeLoadResponse(data)
		if err != nil {
			return
		}
		if (resp.Plan == nil) == (resp.Refusal == "") {
			t.Fatalf("accepted a response with neither or both of plan and refusal: %+v\ninput: %q", resp, data)
		}
		// The final flag decides whether label mode may stand in for a refusal,
		// so parsing has to keep it as the child wrote it, both ways.
		var sent struct {
			Final     bool  `json:"final"`
			Undecided *bool `json:"undecided"`
		}
		if err := json.Unmarshal(data, &sent); err != nil || sent.Final != resp.Final {
			t.Fatalf("parsed final=%v, the response says %v (%v)\ninput: %q", resp.Final, sent.Final, err, data)
		}
		// Recovery restores only on an answer that says it is decided, so an
		// absent field must stay absent and a set one must keep its value.
		if !sameUndecided(sent.Undecided, resp.Undecided) {
			t.Fatalf("parsed undecided=%v, the response says %v\ninput: %q", resp.Undecided, sent.Undecided, data)
		}
		encoded, err := json.Marshal(resp)
		if err != nil {
			t.Fatalf("an accepted response does not encode: %v", err)
		}
		again, err := parseComposeLoadResponse(encoded)
		if err != nil || again.Final != resp.Final || again.Refusal != resp.Refusal || !sameUndecided(again.Undecided, resp.Undecided) {
			t.Fatalf("a response changed across a round trip: %+v then %+v (%v)\ninput: %q", resp, again, err, data)
		}
		if resp.Plan == nil {
			return
		}
		plan, err := validateLoadPlan(resp.Plan, stack, stack, "demo", nameFailed, pinned)
		if err != nil {
			return
		}
		if plan.projectDir != stack {
			t.Fatalf("accepted project directory %q, want %q\ninput: %q", plan.projectDir, stack, data)
		}
		if len(plan.files) == 0 {
			t.Fatalf("accepted a plan with no compose file\ninput: %q", data)
		}
		if plan.projectName != "" && (nameFailed || plan.projectName != "demo") {
			t.Fatalf("accepted project name %q (name lookup failed: %v)\ninput: %q", plan.projectName, nameFailed, data)
		}
		for _, p := range append(append([]string(nil), plan.files...), plan.envFiles...) {
			if !filepath.IsAbs(p) || filepath.Clean(p) != p {
				t.Fatalf("accepted a path that is not absolute and clean: %q\ninput: %q", p, data)
			}
			if !loadFuzzInside(stack, p) {
				t.Fatalf("accepted %q, which leaves the stack directory %q\ninput: %q", p, stack, data)
			}
		}
	})
}

// loadFuzzInside reports whether p stays inside root, walking it one component
// at a time and following every symlink it meets, so a link that dangles is
// judged by where it points.
func loadFuzzInside(root, p string) bool {
	inside := func(path string) bool {
		rel, err := filepath.Rel(root, path)
		return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && !filepath.IsAbs(rel)
	}
	if !inside(p) {
		return false
	}
	rel, _ := filepath.Rel(root, p)
	cur := root
	pending := strings.Split(rel, string(filepath.Separator))
	for hops := 0; len(pending) > 0; {
		comp := pending[0]
		pending = pending[1:]
		if comp == "." || comp == "" {
			continue
		}
		next := filepath.Join(cur, comp)
		info, err := os.Lstat(next)
		if err != nil {
			// Nothing at next, so nothing below it can be a link.
			return inside(filepath.Join(append([]string{next}, pending...)...))
		}
		if info.Mode()&os.ModeSymlink == 0 {
			cur = next
			continue
		}
		if hops++; hops > 40 {
			return false
		}
		target, err := os.Readlink(next)
		if err != nil {
			return false
		}
		if !filepath.IsAbs(target) {
			target = filepath.Join(cur, target)
		}
		target = filepath.Clean(target)
		if !inside(target) {
			return false
		}
		trel, _ := filepath.Rel(root, target)
		cur = root
		pending = append(strings.Split(trel, string(filepath.Separator)), pending...)
	}
	return true
}

func sameUndecided(a, b *bool) bool {
	return (a == nil) == (b == nil) && (a == nil || *a == *b)
}
