// SPDX-License-Identifier: MIT

package docker

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// stackFileRelFixture is a stacks directory holding a sibling stack "other"
// with a file in it, so a write that strays into a neighbour is observable.
func stackFileRelFixture(t *testing.T) (cm *ComposeManager, parent string) {
	t.Helper()
	parent = t.TempDir()
	stacks := filepath.Join(parent, "stacks")
	if err := os.MkdirAll(filepath.Join(stacks, "other"), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(parent, "outside"), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(stacks, "other", "keep.txt"), []byte("keep"), 0o640); err != nil {
		t.Fatal(err)
	}
	return &ComposeManager{stacksDir: stacks}, parent
}

func decodeComposeBody(t *testing.T, body string) ComposeRequest {
	t.Helper()
	var req ComposeRequest
	if err := json.Unmarshal([]byte(body), &req); err != nil {
		t.Fatalf("decoding %q: %v", body, err)
	}
	return req
}

// TestComposeRequestInvalidUTF8SeenOnceByBothSides pins the finding behind
// FUZZ-COMPOSE-REQ-VALIDATE-3F60: encoding/json replaces invalid UTF-8 in
// strings with U+FFFD while decoding, so validateRequest and writeStackFiles
// receive the same, already-normalized bytes. The crasher's invalid bytes were
// incidental; the cause was a file key that climbs out of the stack directory
// and back into it, landing on the directory itself.
func TestComposeRequestInvalidUTF8SeenOnceByBothSides(t *testing.T) {
	t.Parallel()

	req := decodeComposeBody(t, "{\"stackName\":\"\xa5\",\"files\":{\"a\xd3.yml\":\"x\"}}")
	if req.StackName != "�" {
		t.Fatalf("StackName = %q, want it normalized to U+FFFD by the JSON decoder", req.StackName)
	}
	if _, ok := req.Files["a�.yml"]; !ok {
		t.Fatalf("Files keys = %q, want the key normalized to U+FFFD", req.Files)
	}

	cm, _ := stackFileRelFixture(t)
	if _, err := cm.validateRequest(req); err != nil {
		t.Fatalf("validateRequest: %v", err)
	}
	if err := cm.writeStackFiles(req); err != nil {
		t.Fatalf("writeStackFiles: %v", err)
	}
	if _, err := os.Stat(filepath.Join(cm.stacksDir, "�", "a�.yml")); err != nil {
		t.Fatalf("the file did not land where validation resolved it: %v", err)
	}
}

// TestComposeRequestRejectsFuzzCrasher3F60 replays the crasher through the
// full pipeline: validation must refuse it, so the writer is never asked to
// rename a staged file onto the stack directory.
func TestComposeRequestRejectsFuzzCrasher3F60(t *testing.T) {
	t.Parallel()

	req := decodeComposeBody(t, "{\"stACkNAme\":\"\xa5\",\"files\":{\"../\xd3\":\"\"}}")
	cm, _ := stackFileRelFixture(t)
	_, err := cm.validateRequest(req)
	if err == nil || !strings.Contains(err.Error(), "names the stack directory") {
		t.Fatalf("validateRequest error = %v, want a refusal naming the stack directory", err)
	}
}

// TestComposeRequestFileKeysCannotLeaveTheStack answers whether any spelling
// writes outside the stack directory or into a sibling stack. Every variant is
// refused by validateRequest and by the writer on its own, and neither the
// sibling stack nor the directory beside stacks/ changes.
func TestComposeRequestFileKeysCannotLeaveTheStack(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name string
		body string
	}{
		{"sibling stack", `{"stackName":"app","files":{"../other/x":"pwned"}}`},
		{"sibling stack overwrite", `{"stackName":"app","files":{"../other/keep.txt":"pwned"}}`},
		{"sibling stack dir itself", `{"stackName":"app","files":{"../other":"pwned"}}`},
		{"two levels up", `{"stackName":"app","files":{"../../outside/x":"pwned"}}`},
		{"stacks dir itself", `{"stackName":"app","files":{"..":"pwned"}}`},
		{"stacks dir with trailing slash", `{"stackName":"app","files":{"../":"pwned"}}`},
		{"nested climb to sibling", `{"stackName":"app","files":{"a/../../other/x":"pwned"}}`},
		{"invalid bytes in sibling name", "{\"stackName\":\"app\",\"files\":{\"../ot\xa5her/x\":\"pwned\"}}"},
		{"invalid bytes fold onto the stack name", "{\"stackName\":\"\xa5\",\"files\":{\"../\xd3/x\":\"in\",\"../\xa5/../other/x\":\"pwned\"}}"},
		{"nested stack dir climbing to its parent", `{"stackName":"app","stackDir":"g/app","files":{"../x":"pwned"}}`},
		{"stack dir climbing", `{"stackName":"app","stackDir":"g/../../outside","files":{"x":"pwned"}}`},
		{"env file via sibling", `{"stackName":"app","files":{"../other/.env.drydock":"pwned"}}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			cm, parent := stackFileRelFixture(t)
			req := decodeComposeBody(t, tc.body)
			if _, err := cm.validateRequest(req); err == nil {
				t.Fatalf("validateRequest accepted %s", tc.body)
			}

			if err := cm.writeStackFiles(req); err == nil {
				t.Fatalf("writeStackFiles accepted %s", tc.body)
			}
			assertTreeUntouched(t, cm, parent)
		})
	}
}

// assertTreeUntouched checks nothing was written beside stacks/, in the
// sibling stack, or anywhere in the stacks directory but the sibling's own file.
func assertTreeUntouched(t *testing.T, cm *ComposeManager, parent string) {
	t.Helper()
	outside, err := os.ReadDir(filepath.Join(parent, "outside"))
	if err != nil || len(outside) != 0 {
		t.Fatalf("outside/ = %v, %v; want empty", outside, err)
	}
	entries, err := os.ReadDir(parent)
	if err != nil || len(entries) != 2 {
		t.Fatalf("parent entries = %v, %v; want only stacks and outside", entries, err)
	}
	got, err := os.ReadFile(filepath.Join(cm.stacksDir, "other", "keep.txt"))
	if err != nil || string(got) != "keep" {
		t.Fatalf("sibling file = %q, %v; want it unchanged", got, err)
	}
	sibling, err := os.ReadDir(filepath.Join(cm.stacksDir, "other"))
	if err != nil || len(sibling) != 1 {
		t.Fatalf("sibling stack entries = %v, %v; want only keep.txt", sibling, err)
	}
}

// TestComposeRequestClimbingKeyThatReturnsToTheStack covers a "../" key that
// resolves back inside the stack: it is the same file as its plain spelling.
func TestComposeRequestClimbingKeyThatReturnsToTheStack(t *testing.T) {
	t.Parallel()

	t.Run("accepted and written inside the stack", func(t *testing.T) {
		t.Parallel()
		cm, _ := stackFileRelFixture(t)
		req := decodeComposeBody(t, `{"stackName":"app","files":{"../app/sub/x.txt":"in","y/../z.txt":"in"}}`)
		if _, err := cm.validateRequest(req); err != nil {
			t.Fatalf("validateRequest: %v", err)
		}
		if err := cm.writeStackFiles(req); err != nil {
			t.Fatalf("writeStackFiles: %v", err)
		}
		for _, name := range []string{"sub/x.txt", "z.txt"} {
			if _, err := os.Stat(filepath.Join(cm.stacksDir, "app", filepath.FromSlash(name))); err != nil {
				t.Fatalf("%s did not land inside the stack: %v", name, err)
			}
		}
	})

	refused := []struct {
		name string
		body string
		want string
	}{
		{"the stack directory itself", `{"stackName":"app","files":{"../app":"x"}}`, "names the stack directory"},
		{"the stack directory with a slash", `{"stackName":"app","files":{"../app/":"x"}}`, "names the stack directory"},
		{"nested stack directory", `{"stackName":"app","stackDir":"g/app","files":{"../app":"x"}}`, "names the stack directory"},
		{"same file as its plain spelling", `{"stackName":"app","files":{"x.txt":"a","../app/x.txt":"b"}}`, "resolve to the same file"},
		{"same file as the env file", `{"stackName":"app","envVars":{"A":"b"},"files":{"../app/.env.drydock":"b"}}`, "resolve to the same file"},
		{"clearEnvFile and the env file", `{"stackName":"app","clearEnvFile":true,"files":{"../app/.env.drydock":"b"}}`, "clearEnvFile conflicts"},
		{"file and its own directory", `{"stackName":"app","files":{"d":"a","../app/d/e":"b"}}`, "needs it to be a directory"},
	}
	for _, tc := range refused {
		t.Run("refused: "+tc.name, func(t *testing.T) {
			t.Parallel()
			cm, parent := stackFileRelFixture(t)
			req := decodeComposeBody(t, tc.body)
			_, err := cm.validateRequest(req)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("validateRequest error = %v, want %q", err, tc.want)
			}
			assertTreeUntouched(t, cm, parent)
		})
	}
}
