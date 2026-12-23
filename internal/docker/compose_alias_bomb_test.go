// SPDX-License-Identifier: MIT

package docker

import (
	"fmt"
	"runtime"
	"strings"
	"testing"
	"time"
)

func aliasFanout(levels, width int) string {
	var b strings.Builder
	b.WriteString("services:\n  a:\n    image: x\nx-bomb:\n")
	b.WriteString("  l0: &l0 [\"lol\", \"lol\", \"lol\", \"lol\", \"lol\", \"lol\", \"lol\", \"lol\", \"lol\"]\n")
	for i := 1; i < levels; i++ {
		refs := make([]string, width)
		for j := range refs {
			refs[j] = fmt.Sprintf("*l%d", i-1)
		}
		fmt.Fprintf(&b, "  l%d: &l%d [%s]\n", i, i, strings.Join(refs, ", "))
	}
	return b.String()
}

var aliasBombPayloads = map[string]string{
	"self-merge-flow":  "services:\n  a:\n    image: x\nx: &a {<<: *a}\n",
	"self-merge-block": "services:\n  a:\n    image: x\nx: &a\n  <<: *a\n  k: v\n",
	"self-merge-seq":   "services:\n  a:\n    image: x\nx: &a\n  <<: [*a]\n",
	"fanout-9x9":       aliasFanout(9, 9),
}

const (
	aliasBombTimeLimit = 5 * time.Second
	aliasBombMemLimit  = 64 << 20
)

// TestComposeAliasBombsRefused feeds self-merging anchors and a billion-laughs
// alias fan-out through the guard, once with the project-name decode the agent
// runs before the loader and once with compose-go's loader alone. Each must be
// a clean refusal, quickly and without allocating much.
func TestComposeAliasBombsRefused(t *testing.T) {
	for _, mode := range []string{"name", "loader"} {
		for name, compose := range aliasBombPayloads {
			t.Run(mode+"/"+name, func(t *testing.T) {
				cm, stack, _ := guardFixture(t, compose, nil)
				nameFor := func(files []string) (string, error) { return "app", nil }
				if mode == "name" {
					nameFor = func(files []string) (string, error) {
						_, err := declaresNameInFiles(cm.stacksDir, stack, files)
						return "app", err
					}
				}
				var before, after runtime.MemStats
				runtime.ReadMemStats(&before)
				start := time.Now()
				done := make(chan error, 1)
				go func() {
					_, err := cm.guardComposeInputs(t.Context(), guardReq(), cm.buildEnv(), nameFor)
					done <- err
				}()
				select {
				case err := <-done:
					runtime.ReadMemStats(&after)
					if err == nil {
						t.Fatal("alias bomb was accepted")
					}
					if !strings.Contains(err.Error(), "refusing compose input") {
						t.Fatalf("not a clean refusal: %v", err)
					}
					if d := time.Since(start); d > aliasBombTimeLimit {
						t.Fatalf("took %v", d)
					}
					if n := after.TotalAlloc - before.TotalAlloc; n > aliasBombMemLimit {
						t.Fatalf("allocated %d MiB", n>>20)
					}
				case <-time.After(aliasBombTimeLimit):
					t.Fatal("still running after the time limit")
				}
			})
		}
	}
}

func TestComposeFileNameRefusesAliasBombs(t *testing.T) {
	for name, compose := range aliasBombPayloads {
		if _, err := composeFileName([]byte(compose)); err == nil {
			t.Errorf("%s: composeFileName accepted an alias bomb", name)
		}
	}
}

// TestComposeLegitAnchorsAccepted keeps the bound from catching real files: a
// large compose file whose services all merge shared anchors.
func TestComposeLegitAnchorsAccepted(t *testing.T) {
	var b strings.Builder
	b.WriteString("name: big\nx-common: &common\n  image: nginx\n  restart: always\n  environment: &env\n    A: \"1\"\n    B: \"2\"\nservices:\n")
	for i := 0; i < 300; i++ {
		fmt.Fprintf(&b, "  s%d:\n    <<: *common\n    environment: *env\n", i)
	}
	cm, stack, _ := guardFixture(t, b.String(), nil)
	if _, err := cm.guardComposeInputs(t.Context(), guardReq(), cm.buildEnv(), func(files []string) (string, error) {
		_, err := declaresNameInFiles(cm.stacksDir, stack, files)
		return "big", err
	}); err != nil {
		t.Fatalf("legit anchors refused: %v", err)
	}
}
