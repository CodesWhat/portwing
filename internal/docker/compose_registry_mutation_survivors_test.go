// SPDX-License-Identifier: MIT

package docker

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// asciiLower must fold the first and last capitals too.
func TestAsciiLower_FoldsBothEndsOfTheAlphabet(t *testing.T) {
	if got := string(asciiLower([]byte("AZaz@[`{"))); got != "azaz@[`{" {
		t.Fatalf("asciiLower = %q, want %q", got, "azaz@[`{")
	}
}

// A port made of the digit 9 or 0 is still numeric.
func TestSplitRegistryPort_DigitEdges(t *testing.T) {
	for _, tc := range []struct{ server, host, port string }{
		{"reg.example.com:9", "reg.example.com", "9"},
		{"reg.example.com:0", "reg.example.com", "0"},
		{"reg.example.com:9090", "reg.example.com", "9090"},
	} {
		host, port, ok := splitRegistryPort(tc.server)
		if !ok || host != tc.host || port != tc.port {
			t.Errorf("splitRegistryPort(%q) = %q, %q, %v", tc.server, host, port, ok)
		}
	}
	for _, server := range []string{"reg.example.com:/", "reg.example.com::", "reg.example.com:9:"} {
		if _, _, ok := splitRegistryPort(server); ok {
			t.Errorf("splitRegistryPort(%q) accepted a non-numeric port", server)
		}
	}
}

// Exactly maxRegistryHostSpellings spellings is under the cap: nothing is
// dropped and nothing is logged as truncated.
func TestRegistryHostSpellings_AtTheCapIsNotTruncated(t *testing.T) {
	const host = "reg.example.com"
	letters := []int{0, 1, 2, 4, 5, 6} // skip the dot at index 3
	var text strings.Builder
	for i := 1; i <= maxRegistryHostSpellings; i++ {
		b := []byte(host)
		for bit, at := range letters {
			if i&(1<<bit) != 0 {
				b[at] -= 'a' - 'A'
			}
		}
		text.Write(b)
		text.WriteByte(' ')
	}

	var logs bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })

	got := registryHostSpellings(host, []byte(text.String()))
	if len(got) != maxRegistryHostSpellings {
		t.Fatalf("len = %d, want %d", len(got), maxRegistryHostSpellings)
	}
	if strings.Contains(logs.String(), "truncated") {
		t.Fatalf("truncation logged at exactly the cap: %s", logs.String())
	}
}

func copyLoginConfig(t *testing.T, auths map[string]string) (dir string) {
	t.Helper()
	dir = t.TempDir()
	parts := make([]string, 0, len(auths))
	for k, v := range auths {
		parts = append(parts, `"`+k+`":`+v)
	}
	body := `{"auths":{` + strings.Join(parts, ",") + `}}`
	if err := os.WriteFile(filepath.Join(dir, "config.json"), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return dir
}

func readCopiedAuths(t *testing.T, dir string) map[string]json.RawMessage {
	t.Helper()
	var cfg struct {
		Auths map[string]json.RawMessage `json:"auths"`
	}
	if err := json.Unmarshal(mustReadFile(t, filepath.Join(dir, "config.json")), &cfg); err != nil {
		t.Fatal(err)
	}
	return cfg.Auths
}

// A non-Hub login is copied from its own key, not from a Docker Hub entry
// that happens to sit in the same config.
func TestCopyRegistryLogin_NonHubIgnoresTheHubEntry(t *testing.T) {
	const own, hub = `{"auth":"b3duOnB3"}`, `{"auth":"aHViOnB3"}`
	dir := copyLoginConfig(t, map[string]string{"reg.example.com": own, dockerHubConfigKey: hub})
	if err := copyRegistryLogin(dir, "reg.example.com", []string{"Reg.Example.COM"}); err != nil {
		t.Fatal(err)
	}
	auths := readCopiedAuths(t, dir)
	if got := string(auths["Reg.Example.COM"]); got != own {
		t.Fatalf("spelling entry = %s, want the registry's own %s", got, own)
	}
}

// A Hub login is copied from the Hub config key, not from a bare docker.io
// entry.
func TestCopyRegistryLogin_HubUsesTheHubConfigKey(t *testing.T) {
	const hub, bare = `{"auth":"aHViOnB3"}`, `{"auth":"YmFyZTpwdw=="}`
	dir := copyLoginConfig(t, map[string]string{dockerHubConfigKey: hub, "docker.io": bare})
	if err := copyRegistryLogin(dir, "docker.io", nil); err != nil {
		t.Fatal(err)
	}
	auths := readCopiedAuths(t, dir)
	for _, key := range dockerHubAuthKeys {
		if got := string(auths[key]); got != hub {
			t.Errorf("auths[%q] = %s, want %s", key, got, hub)
		}
	}
}

// A non-Hub login with no other-case spellings has nothing to copy, so the
// config docker login left is not read or rewritten at all.
func TestExecute_NoSpellingsLeavesTheLoginConfigAlone(t *testing.T) {
	t.Setenv("TMPDIR", t.TempDir())
	t.Setenv("DOCKER_CONFIG", writeOperatorConfig(t, `{"auths":{"ghcr.io":{"auth":"Z2g="}}}`))
	out := t.TempDir()
	binDir := t.TempDir()
	script := "#!/bin/sh\n" +
		"if [ \"$1\" = login ]; then\n" +
		"  cat >/dev/null\n" +
		"  echo 'not json' > \"$DOCKER_CONFIG/config.json\"\n" +
		"  exit 0\n" +
		"fi\n" +
		"cp \"$DOCKER_CONFIG/config.json\" \"$PORTWING_TEST_OUT/compose-config.json\"\n" +
		"exit 0\n"
	if err := os.WriteFile(filepath.Join(binDir, "docker"), []byte(script), 0o755); err != nil { // #nosec G306 -- test stand-in must be executable.
		t.Fatal(err)
	}
	t.Setenv("PORTWING_TEST_OUT", out)
	t.Setenv("PATH", binDir+string(filepath.ListSeparator)+os.Getenv("PATH"))

	cm := newIsolationManager(t, "app")
	resp, err := cm.Execute(t.Context(), ComposeRequest{
		StackName:    "app",
		Operation:    "down",
		RegistryAuth: &RegistryAuth{Server: "reg.example.com", Username: "alice", Password: "pw"},
	})
	if err != nil || !resp.Success {
		t.Fatalf("Execute = %+v, %v; want success without a copy step", resp, err)
	}
}

// A spelling that starts the text is found: bytes.Index reports it at offset
// 0, which is a match, not a miss.
func TestRegistryHostSpellings_MatchAtOffsetZero(t *testing.T) {
	got := registryHostSpellings("reg.example.com", []byte("REG.example.com/app"))
	if len(got) != 1 || got[0] != "REG.example.com" {
		t.Fatalf("registryHostSpellings = %q, want [REG.example.com]", got)
	}
}

// The Docker Hub key list is sized once: three hostnames in three spellings
// plus the legacy v1 key, with no spare capacity and no regrowth.
func TestRegistryConfigKeys_DockerHubSizedOnce(t *testing.T) {
	keys := registryConfigKeys("docker.io")
	if len(keys) != 10 {
		t.Fatalf("len(keys) = %d, want 10: %q", len(keys), keys)
	}
	if cap(keys) != len(keys) {
		t.Fatalf("cap(keys) = %d, want %d", cap(keys), len(keys))
	}
}
