// SPDX-License-Identifier: MIT

package docker

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

const operatorConfigFixture = `{
  "auths": {
    "old.example.com": {"auth": "b3A6cA=="},
    "reg.example.com": {"auth": "b3BlcjpvbGQ="}
  },
  "credsStore": "operator-store",
  "credHelpers": {
    "other.example.com": "operator-helper",
    "https://reg.example.com/": "operator-helper"
  },
  "proxies": {"default": {"httpProxy": "http://proxy.internal:3128"}}
}
`

func writeOperatorConfig(t *testing.T, body string) (dir string) {
	t.Helper()
	dir = t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "config.json"), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return dir
}

func mustReadFile(t *testing.T, path string) []byte {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func decodeConfig(t *testing.T, raw []byte) (cfg struct {
	Auths       map[string]json.RawMessage `json:"auths"`
	CredsStore  string                     `json:"credsStore"`
	CredHelpers map[string]string          `json:"credHelpers"`
	Proxies     json.RawMessage            `json:"proxies"`
}) {
	t.Helper()
	if err := json.Unmarshal(raw, &cfg); err != nil {
		t.Fatalf("config.json is not valid JSON: %v\n%s", err, raw)
	}
	return cfg
}

func TestNewRegistryConfigDir_KeepsOtherHelpersAndDropsSuppliedRegistry(t *testing.T) {
	t.Setenv("TMPDIR", t.TempDir())
	opDir := writeOperatorConfig(t, operatorConfigFixture)
	before := mustReadFile(t, filepath.Join(opDir, "config.json"))

	dir, cleanup, err := newRegistryConfigDir(t.TempDir(), opDir, "https://reg.example.com")
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()

	info, err := os.Stat(dir)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o700 {
		t.Errorf("config dir mode = %v, want 0700", info.Mode().Perm())
	}
	cfgInfo, err := os.Stat(filepath.Join(dir, "config.json"))
	if err != nil {
		t.Fatal(err)
	}
	if cfgInfo.Mode().Perm() != 0o600 {
		t.Errorf("config.json mode = %v, want 0600", cfgInfo.Mode().Perm())
	}

	cfg := decodeConfig(t, mustReadFile(t, filepath.Join(dir, "config.json")))
	if cfg.CredsStore != "operator-store" {
		t.Errorf("credsStore = %q, want it copied", cfg.CredsStore)
	}
	if got := cfg.CredHelpers["other.example.com"]; got != "operator-helper" {
		t.Errorf("credHelpers[other.example.com] = %q, want the operator helper kept", got)
	}
	if _, ok := cfg.CredHelpers["https://reg.example.com/"]; ok {
		t.Error("operator credHelpers entry for the supplied registry was kept, it would win over the request login")
	}
	// With a credsStore set, an empty helper forces the file store for the
	// supplied registry, in every form the CLI looks it up under.
	for _, key := range []string{"https://reg.example.com", "reg.example.com"} {
		if got, ok := cfg.CredHelpers[key]; !ok || got != "" {
			t.Errorf("credHelpers[%q] = %q (present %v), want an empty override", key, got, ok)
		}
	}
	if _, ok := cfg.Auths["old.example.com"]; !ok {
		t.Error("operator auths for another registry were dropped")
	}
	if _, ok := cfg.Auths["reg.example.com"]; ok {
		t.Error("operator auths for the supplied registry were kept")
	}
	if !strings.Contains(string(cfg.Proxies), "proxy.internal") {
		t.Error("unrelated operator config keys were not carried over")
	}

	after := mustReadFile(t, filepath.Join(opDir, "config.json"))
	if string(after) != string(before) {
		t.Errorf("operator config changed:\nbefore %s\nafter  %s", before, after)
	}

	cleanup()
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Errorf("config dir still exists after cleanup: %v", err)
	}
}

func TestNewRegistryConfigDir_DockerHubAliasesAreOneRegistry(t *testing.T) {
	t.Setenv("TMPDIR", t.TempDir())
	opDir := writeOperatorConfig(t, `{"credHelpers":{"https://index.docker.io/v1/":"hub-helper","ghcr.io":"gh-helper"}}`)

	dir, cleanup, err := newRegistryConfigDir(t.TempDir(), opDir, "docker.io")
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()

	cfg := decodeConfig(t, mustReadFile(t, filepath.Join(dir, "config.json")))
	if got := cfg.CredHelpers["https://index.docker.io/v1/"]; got != "" {
		t.Errorf("Docker Hub helper %q survived a request that supplied docker.io", got)
	}
	if cfg.CredHelpers["ghcr.io"] != "gh-helper" {
		t.Errorf("credHelpers[ghcr.io] = %q, want kept", cfg.CredHelpers["ghcr.io"])
	}
	if cfg.CredsStore != "" {
		t.Errorf("credsStore = %q, want none (operator had none)", cfg.CredsStore)
	}
}

func TestNewRegistryConfigDir_NullCredHelpersWithCredsStore(t *testing.T) {
	t.Setenv("TMPDIR", t.TempDir())
	opDir := writeOperatorConfig(t, `{"credsStore":"operator-store","credHelpers":null,"auths":null}`)

	dir, cleanup, err := newRegistryConfigDir(t.TempDir(), opDir, "reg.example.com")
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()

	cfg := decodeConfig(t, mustReadFile(t, filepath.Join(dir, "config.json")))
	if got, ok := cfg.CredHelpers["reg.example.com"]; !ok || got != "" {
		t.Errorf("credHelpers[reg.example.com] = %q (present %v), want an empty override", got, ok)
	}
}

func TestNewRegistryConfigDir_NoOperatorConfig(t *testing.T) {
	t.Setenv("TMPDIR", t.TempDir())
	t.Setenv("PATH", t.TempDir()) // no host credential helper to auto-detect
	dir, cleanup, err := newRegistryConfigDir(t.TempDir(), filepath.Join(t.TempDir(), "absent"), "reg.example.com")
	if err != nil {
		t.Fatalf("missing operator config must not be an error: %v", err)
	}
	defer cleanup()
	cfg := decodeConfig(t, mustReadFile(t, filepath.Join(dir, "config.json")))
	if len(cfg.Auths) != 0 || cfg.CredsStore != "" {
		t.Errorf("config = %+v, want no auths and no credsStore", cfg)
	}
	for _, key := range []string{"reg.example.com", "https://reg.example.com"} {
		if got, ok := cfg.CredHelpers[key]; !ok || got != "" {
			t.Errorf("credHelpers[%q] = %q (present %v), want an empty file-store override", key, got, ok)
		}
	}
}

// With no credsStore and nothing left after the supplied registry is removed,
// the CLI would auto-select a host helper. The override must still be there.
func TestNewRegistryConfigDir_FileStoreOverrideWithoutCredsStore(t *testing.T) {
	t.Setenv("TMPDIR", t.TempDir())
	t.Setenv("PATH", t.TempDir()) // no host credential helper to auto-detect
	for name, body := range map[string]string{
		"only the target in auths": `{"auths":{"reg.example.com":{"auth":"b3BlcjpvbGQ="}}}`,
		"empty operator config":    `{}`,
		"other registry only":      `{"auths":{"old.example.com":{"auth":"b3A6cA=="}}}`,
	} {
		t.Run(name, func(t *testing.T) {
			opDir := writeOperatorConfig(t, body)
			dir, cleanup, err := newRegistryConfigDir(t.TempDir(), opDir, "reg.example.com")
			if err != nil {
				t.Fatal(err)
			}
			cfg := decodeConfig(t, mustReadFile(t, filepath.Join(dir, "config.json")))
			if cfg.CredsStore != "" {
				t.Errorf("credsStore = %q, want none", cfg.CredsStore)
			}
			for _, key := range []string{"reg.example.com", "https://reg.example.com"} {
				if got, ok := cfg.CredHelpers[key]; !ok || got != "" {
					t.Errorf("credHelpers[%q] = %q (present %v), want an empty file-store override", key, got, ok)
				}
			}
			cleanup()
			if _, err := os.Stat(dir); !os.IsNotExist(err) {
				t.Errorf("config dir still exists after cleanup: %v", err)
			}
		})
	}
}

func TestNewRegistryConfigDir_MalformedOperatorConfigLeavesNothingBehind(t *testing.T) {
	tmp := t.TempDir()
	opDir := writeOperatorConfig(t, `{"credHelpers": [`)

	if _, _, err := newRegistryConfigDir(tmp, opDir, "reg.example.com"); err == nil {
		t.Fatal("expected an error for a malformed operator config")
	}
	entries, err := os.ReadDir(tmp)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Errorf("temp dir not empty after failure: %v", entries)
	}
}

func TestNewRegistryConfigDir_LinksOperatorCLIPlugins(t *testing.T) {
	t.Setenv("TMPDIR", t.TempDir())
	opDir := writeOperatorConfig(t, `{}`)
	if err := os.Mkdir(filepath.Join(opDir, "cli-plugins"), 0o755); err != nil {
		t.Fatal(err)
	}
	dir, cleanup, err := newRegistryConfigDir(t.TempDir(), opDir, "reg.example.com")
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	if _, err := os.Stat(filepath.Join(dir, "cli-plugins")); err != nil {
		t.Errorf("cli-plugins not visible from the request config dir: %v", err)
	}
}

func TestWithDockerConfig_ReplacesExistingEntry(t *testing.T) {
	got := withDockerConfig([]string{"A=1", "DOCKER_CONFIG=/operator", "B=2"}, "/req")
	want := []string{"A=1", "B=2", "DOCKER_CONFIG=/req"}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Errorf("env = %q, want %q", got, want)
	}
}

// fakeIsolationDocker installs a docker that behaves like a file-store login:
// "login" appends the password from stdin to $DOCKER_CONFIG/logins, then waits
// until $PORTWING_TEST_LOGINS logins have happened anywhere, so overlapping
// requests have all logged in before any pulls. "compose" records, per stack
// directory, the DOCKER_CONFIG it ran with, the logins visible in it and its
// config.json. Not for parallel tests: it goes through PATH and TMPDIR.
func fakeIsolationDocker(t *testing.T, loginExit string, composeExit string, overlap int) (out string) {
	t.Helper()
	out = t.TempDir()
	script := `#!/bin/sh
if [ "$1" = "login" ]; then
  pw=$(cat)
  if [ "` + loginExit + `" != "0" ]; then echo "unauthorized" >&2; exit ` + loginExit + `; fi
  echo "$pw" >> "$DOCKER_CONFIG/logins"
  echo "$DOCKER_CONFIG" > "$PORTWING_TEST_OUT/cfgdir-$pw"
  : > "$PORTWING_TEST_OUT/logged-$$"
  i=0
  while [ "$(ls "$PORTWING_TEST_OUT" | grep -c '^logged-')" -lt "$PORTWING_TEST_LOGINS" ] && [ $i -lt 200 ]; do
    sleep 0.05; i=$((i+1))
  done
  exit 0
fi
stack=$(basename "$PWD")
echo "$DOCKER_CONFIG" > "$PORTWING_TEST_OUT/compose-cfgdir-$stack"
cat "$DOCKER_CONFIG/logins" > "$PORTWING_TEST_OUT/compose-logins-$stack" 2>/dev/null
cat "$DOCKER_CONFIG/config.json" > "$PORTWING_TEST_OUT/compose-config-$stack" 2>/dev/null
exit ` + composeExit + `
`
	binDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(binDir, "docker"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PORTWING_TEST_OUT", out)
	t.Setenv("PORTWING_TEST_LOGINS", string(rune('0'+overlap)))
	t.Setenv("PATH", binDir+string(filepath.ListSeparator)+os.Getenv("PATH"))
	return out
}

func newIsolationManager(t *testing.T, stacks ...string) *ComposeManager {
	t.Helper()
	dir := t.TempDir()
	for _, s := range stacks {
		mkStack(t, filepath.Join(dir, s))
	}
	return &ComposeManager{stacksDir: dir, composeBin: "docker", isV2: true}
}

func composeFile() map[string]string {
	return map[string]string{"compose.yaml": "name: app\nservices: {}\n"}
}

func TestExecute_ConcurrentRegistryLoginsAreIsolated(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("TMPDIR", tmp)
	opDir := writeOperatorConfig(t, operatorConfigFixture)
	t.Setenv("DOCKER_CONFIG", opDir)
	before := mustReadFile(t, filepath.Join(opDir, "config.json"))
	out := fakeIsolationDocker(t, "0", "0", 2)
	cm := newIsolationManager(t, "alpha", "beta")

	var wg sync.WaitGroup
	results := make([]*ComposeResponse, 2)
	for i, c := range []struct{ stack, user, pw string }{
		{"alpha", "alice", "pw-alpha"},
		{"beta", "bob", "pw-beta"},
	} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			resp, err := cm.Execute(t.Context(), ComposeRequest{
				StackName: c.stack, Operation: "up", Files: composeFile(),
				RegistryAuth: &RegistryAuth{Server: "reg.example.com", Username: c.user, Password: c.pw},
			})
			if err != nil {
				t.Errorf("Execute %s: %v", c.stack, err)
			}
			results[i] = resp
		}()
	}
	wg.Wait()
	for i, resp := range results {
		if resp == nil || !resp.Success {
			t.Fatalf("request %d = %+v, want success", i, resp)
		}
	}

	for _, c := range []struct{ stack, own, other string }{
		{"alpha", "pw-alpha", "pw-beta"},
		{"beta", "pw-beta", "pw-alpha"},
	} {
		logins := string(mustReadFile(t, filepath.Join(out, "compose-logins-"+c.stack)))
		if strings.TrimSpace(logins) != c.own {
			t.Errorf("compose for %s saw logins %q, want only %q", c.stack, logins, c.own)
		}
		if strings.Contains(logins, c.other) {
			t.Errorf("compose for %s saw the other request's login", c.stack)
		}
		cfgDir := strings.TrimSpace(string(mustReadFile(t, filepath.Join(out, "compose-cfgdir-"+c.stack))))
		if cfgDir == opDir {
			t.Errorf("compose for %s ran with the operator's DOCKER_CONFIG", c.stack)
		}
		// Helpers for registries the request didn't supply still work.
		cfg := decodeConfig(t, mustReadFile(t, filepath.Join(out, "compose-config-"+c.stack)))
		if cfg.CredHelpers["other.example.com"] != "operator-helper" || cfg.CredsStore != "operator-store" {
			t.Errorf("compose for %s lost the operator's helpers: %+v", c.stack, cfg)
		}
	}
	a := strings.TrimSpace(string(mustReadFile(t, filepath.Join(out, "compose-cfgdir-alpha"))))
	b := strings.TrimSpace(string(mustReadFile(t, filepath.Join(out, "compose-cfgdir-beta"))))
	if a == b {
		t.Errorf("both requests shared one DOCKER_CONFIG %q", a)
	}

	after := mustReadFile(t, filepath.Join(opDir, "config.json"))
	if string(after) != string(before) {
		t.Errorf("operator config changed:\nbefore %s\nafter  %s", before, after)
	}
	if _, err := os.Stat(filepath.Join(opDir, "logins")); !os.IsNotExist(err) {
		t.Errorf("a login was written into the operator's config dir (err %v)", err)
	}
	if entries := scratchLeftovers(tmp); len(entries) != 0 {
		t.Errorf("request config dirs left behind: %v", entries)
	}
}

func TestExecute_RegistryConfigRemovedOnEveryExit(t *testing.T) {
	for _, tc := range []struct {
		name, loginExit, composeExit string
	}{
		{"login fails", "1", "0"},
		{"compose fails", "0", "1"},
		{"success", "0", "0"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tmp := t.TempDir()
			t.Setenv("TMPDIR", tmp)
			opDir := writeOperatorConfig(t, operatorConfigFixture)
			t.Setenv("DOCKER_CONFIG", opDir)
			fakeIsolationDocker(t, tc.loginExit, tc.composeExit, 1)
			cm := newIsolationManager(t, "app")

			resp, err := cm.Execute(t.Context(), ComposeRequest{
				StackName: "app", Operation: "up", Files: composeFile(),
				RegistryAuth: &RegistryAuth{Server: "reg.example.com", Username: "alice", Password: "pw"},
			})
			if err != nil {
				t.Fatal(err)
			}
			if wantOK := tc.loginExit == "0" && tc.composeExit == "0"; resp.Success != wantOK {
				t.Fatalf("response = %+v, want success=%v", resp, wantOK)
			}
			if entries := scratchLeftovers(tmp); len(entries) != 0 {
				t.Errorf("request config dir left behind: %v", entries)
			}
		})
	}
}

// A request cancelled while docker login is still running leaves no config
// directory behind.
func TestExecute_RegistryConfigRemovedOnCancel(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("TMPDIR", tmp)
	t.Setenv("DOCKER_CONFIG", writeOperatorConfig(t, operatorConfigFixture))
	// Two logins are awaited but only one happens, so login blocks until the
	// request is cancelled.
	fakeIsolationDocker(t, "0", "0", 2)
	cm := newIsolationManager(t, "app")

	ctx, cancel := context.WithTimeout(t.Context(), 500*time.Millisecond)
	defer cancel()
	resp, err := cm.Execute(ctx, ComposeRequest{
		StackName: "app", Operation: "up", Files: composeFile(),
		RegistryAuth: &RegistryAuth{Server: "reg.example.com", Username: "alice", Password: "pw"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if resp.Success {
		t.Fatalf("response = %+v, want a cancelled request to fail", resp)
	}
	if entries := scratchLeftovers(tmp); len(entries) != 0 {
		t.Errorf("request config dir left behind: %v", entries)
	}
}

func TestExecute_WithoutRegistryAuthUsesOperatorConfigUntouched(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("TMPDIR", tmp)
	opDir := writeOperatorConfig(t, operatorConfigFixture)
	t.Setenv("DOCKER_CONFIG", opDir)
	before := mustReadFile(t, filepath.Join(opDir, "config.json"))
	out := fakeIsolationDocker(t, "0", "0", 1)
	cm := newIsolationManager(t, "app")

	resp, err := cm.Execute(t.Context(), ComposeRequest{StackName: "app", Operation: "up", Files: composeFile()})
	if err != nil || !resp.Success {
		t.Fatalf("Execute = %+v, %v", resp, err)
	}
	cfgDir := strings.TrimSpace(string(mustReadFile(t, filepath.Join(out, "compose-cfgdir-app"))))
	if cfgDir != opDir {
		t.Errorf("DOCKER_CONFIG = %q, want the operator's %q", cfgDir, opDir)
	}
	if string(mustReadFile(t, filepath.Join(opDir, "config.json"))) != string(before) {
		t.Error("operator config changed")
	}
	if entries, _ := os.ReadDir(tmp); len(entries) != 0 {
		t.Errorf("a request config dir was created without credentials: %v", entries)
	}
}

// An operator with no credsStore still gets the file-store override in the
// config Compose runs with, so Docker never picks a host helper for the
// request's login, and nothing is left behind afterward.
func TestExecute_NoCredsStoreStillForcesFileStore(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("TMPDIR", tmp)
	opDir := writeOperatorConfig(t, `{"auths":{"old.example.com":{"auth":"b3A6cA=="}}}`)
	t.Setenv("DOCKER_CONFIG", opDir)
	out := fakeIsolationDocker(t, "0", "0", 1)
	cm := newIsolationManager(t, "app")

	resp, err := cm.Execute(t.Context(), ComposeRequest{
		StackName: "app", Operation: "up", Files: composeFile(),
		RegistryAuth: &RegistryAuth{Server: "reg.example.com", Username: "alice", Password: "pw"},
	})
	if err != nil || !resp.Success {
		t.Fatalf("Execute = %+v, %v", resp, err)
	}
	cfg := decodeConfig(t, mustReadFile(t, filepath.Join(out, "compose-config-app")))
	if cfg.CredsStore != "" {
		t.Errorf("credsStore = %q, want none", cfg.CredsStore)
	}
	if got, ok := cfg.CredHelpers["reg.example.com"]; !ok || got != "" {
		t.Errorf("credHelpers[reg.example.com] = %q (present %v), want an empty file-store override", got, ok)
	}
	if entries := scratchLeftovers(tmp); len(entries) != 0 {
		t.Errorf("request config dir left behind: %v", entries)
	}
}

func TestNormalizeRegistryServer(t *testing.T) {
	for in, want := range map[string]string{
		"reg.example.com":                  "reg.example.com",
		"REG.Example.COM":                  "reg.example.com",
		"https://reg.example.com":          "reg.example.com",
		"HTTPS://Reg.Example.Com":          "reg.example.com",
		"https://Reg.Example.Com/":         "reg.example.com",
		"https://reg.example.com:5000":     "reg.example.com:5000",
		"Reg.Example.Com:5000/v2/":         "reg.example.com:5000",
		"http://reg.example.com/some/path": "reg.example.com",
		"docker.io":                        "docker.io",
		"Docker.IO":                        "docker.io",
		"index.docker.io":                  "docker.io",
		"registry-1.docker.io":             "docker.io",
		"https://index.docker.io":          "docker.io",
		"https://index.docker.io/v1/":      "docker.io",
		"HTTPS://Index.Docker.IO/V1/":      "docker.io",
		"https://registry-1.docker.io/v2/": "docker.io",
		"ghcr.io":                          "ghcr.io",
		"https:// ghcr.io":                 "ghcr.io",
		"https:// ghcr.io /v2/":            "ghcr.io",
		"https:// index.docker.io/v1/":     "docker.io",
	} {
		if got := normalizeRegistryServer(in); got != want {
			t.Errorf("normalizeRegistryServer(%q) = %q, want %q", in, got, want)
		}
	}
}

// Every spelling of one registry produces the same override keys and removes
// the operator's entries under every other spelling.
func TestNewRegistryConfigDir_OverrideKeysComeFromNormalizedServer(t *testing.T) {
	t.Setenv("TMPDIR", t.TempDir())
	for _, tc := range []struct {
		server       string
		operatorBody string
		wantKeys     []string
		goneKeys     []string
	}{
		{
			server:       "HTTPS://Reg.Example.COM",
			operatorBody: `{"credsStore":"s","auths":{"Reg.Example.com":{"auth":"x"},"https://reg.example.com/":{"auth":"y"}},"credHelpers":{"REG.example.com":"h"}}`,
			wantKeys:     []string{"reg.example.com", "https://reg.example.com", "http://reg.example.com"},
			goneKeys:     []string{"HTTPS://Reg.Example.COM", "Reg.Example.COM"},
		},
		{
			server:       "index.docker.io",
			operatorBody: `{"credsStore":"s","auths":{"https://index.docker.io/v1/":{"auth":"x"}},"credHelpers":{"registry-1.docker.io":"h"}}`,
			wantKeys:     []string{"docker.io", "https://docker.io", "index.docker.io", "registry-1.docker.io", "https://index.docker.io/v1/"},
		},
		{
			server:       "https://index.docker.io/v1/",
			operatorBody: `{"auths":{"docker.io":{"auth":"x"}}}`,
			wantKeys:     []string{"docker.io", "https://index.docker.io/v1/"},
		},
	} {
		t.Run(tc.server, func(t *testing.T) {
			opDir := writeOperatorConfig(t, tc.operatorBody)
			dir, cleanup, err := newRegistryConfigDir(t.TempDir(), opDir, tc.server)
			if err != nil {
				t.Fatal(err)
			}
			defer cleanup()
			cfg := decodeConfig(t, mustReadFile(t, filepath.Join(dir, "config.json")))
			for _, key := range tc.wantKeys {
				if got, ok := cfg.CredHelpers[key]; !ok || got != "" {
					t.Errorf("credHelpers[%q] = %q (present %v), want an empty override", key, got, ok)
				}
			}
			for _, key := range tc.goneKeys {
				if got, ok := cfg.CredHelpers[key]; ok {
					t.Errorf("credHelpers has the unnormalized key %q = %q", key, got)
				}
			}
			if len(cfg.Auths) != 0 {
				t.Errorf("auths = %v, want every spelling of the supplied registry removed", cfg.Auths)
			}
		})
	}
}

// docker login gets the normalized server, and Execute's override keys match
// the key that login then writes under.
func TestExecute_LoginArgIsNormalizedServer(t *testing.T) {
	for in, want := range map[string]string{
		"HTTPS://Reg.Example.COM": "reg.example.com",
		"Reg.Example.COM:5000":    "reg.example.com:5000",
		"https://Index.Docker.IO": "docker.io",
		"registry-1.docker.io":    "docker.io",
		"docker.io":               "docker.io",
	} {
		t.Run(in, func(t *testing.T) {
			t.Setenv("TMPDIR", t.TempDir())
			opDir := writeOperatorConfig(t, `{}`)
			t.Setenv("DOCKER_CONFIG", opDir)
			binDir := t.TempDir()
			argv := filepath.Join(binDir, "login-argv")
			script := "#!/bin/sh\nif [ \"$1\" = login ]; then cat >/dev/null; printf '%s\\n' \"$@\" > \"$PORTWING_TEST_LOGIN_ARGV\"; fi\nexit 0\n"
			if err := os.WriteFile(filepath.Join(binDir, "docker"), []byte(script), 0o755); err != nil {
				t.Fatal(err)
			}
			t.Setenv("PORTWING_TEST_LOGIN_ARGV", argv)
			t.Setenv("PATH", binDir+string(filepath.ListSeparator)+os.Getenv("PATH"))
			cm := newIsolationManager(t, "app")

			resp, err := cm.Execute(t.Context(), ComposeRequest{
				StackName: "app", Operation: "up", Files: composeFile(),
				RegistryAuth: &RegistryAuth{Server: in, Username: "alice", Password: "pw"},
			})
			if err != nil || !resp.Success {
				t.Fatalf("Execute = %+v, %v", resp, err)
			}
			lines := strings.Split(strings.TrimSpace(string(mustReadFile(t, argv))), "\n")
			if got := lines[len(lines)-1]; got != want {
				t.Errorf("docker login server argument = %q, want %q", got, want)
			}
		})
	}
}

func authConfigValue(env []string) (string, bool) {
	for _, e := range env {
		if v, ok := strings.CutPrefix(e, "DOCKER_AUTH_CONFIG="); ok {
			return v, true
		}
	}
	return "", false
}

func TestWithoutRegistryAuthConfig(t *testing.T) {
	const both = `{"auths":{"Reg.Example.com":{"auth":"eA=="},"https://index.docker.io/v1/":{"auth":"eQ=="},"ghcr.io":{"auth":"eg=="}},"proxies":{"default":{}}}`
	for _, tc := range []struct {
		name, server, in string
		wantKeys         []string
		wantDropped      bool
	}{
		{name: "target removed other kept", server: "https://REG.example.com", in: both, wantKeys: []string{"https://index.docker.io/v1/", "ghcr.io"}},
		{name: "hub alias removes legacy key", server: "index.docker.io", in: both, wantKeys: []string{"Reg.Example.com", "ghcr.io"}},
		{name: "nothing left drops the variable", server: "ghcr.io", in: `{"auths":{"GHCR.io":{"auth":"eg=="}}}`, wantDropped: true},
		{name: "no auths drops the variable", server: "ghcr.io", in: `{}`, wantDropped: true},
		{name: "unparseable drops the variable", server: "ghcr.io", in: `not json`, wantDropped: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := []string{"PATH=/bin", "DOCKER_AUTH_CONFIG=" + tc.in, "HOME=/h"}
			got := withoutRegistryAuthConfig(env, tc.server)
			if len(got) < 2 || got[0] != "PATH=/bin" || got[len(got)-1] != "HOME=/h" {
				t.Fatalf("other entries not preserved in order: %q", got)
			}
			v, ok := authConfigValue(got)
			if tc.wantDropped {
				if ok {
					t.Fatalf("DOCKER_AUTH_CONFIG = %q, want it dropped", v)
				}
				return
			}
			if !ok {
				t.Fatal("DOCKER_AUTH_CONFIG was dropped, want the other registries kept")
			}
			var cfg struct {
				Auths   map[string]json.RawMessage `json:"auths"`
				Proxies json.RawMessage            `json:"proxies"`
			}
			if err := json.Unmarshal([]byte(v), &cfg); err != nil {
				t.Fatalf("rewritten value is not valid JSON: %v\n%s", err, v)
			}
			if len(cfg.Auths) != len(tc.wantKeys) {
				t.Errorf("auths = %v, want keys %v", cfg.Auths, tc.wantKeys)
			}
			for _, k := range tc.wantKeys {
				if _, ok := cfg.Auths[k]; !ok {
					t.Errorf("auths[%q] was dropped", k)
				}
			}
			if cfg.Proxies == nil {
				t.Error("unrelated keys were dropped")
			}
		})
	}
}

// The CLI decodes DOCKER_AUTH_CONFIG like config.json, so a sibling spelling of
// auths merges with the canonical one and can't keep the supplied registry.
func TestWithoutRegistryAuthConfig_SiblingAuthsSpellingsAreFiltered(t *testing.T) {
	in := `{"auths":{"ghcr.io":{"auth":"Z2g="}},"Auths":{"reg.example.com":{"auth":"eA=="}},"proxies":{"default":{}}}`
	got := withoutRegistryAuthConfig([]string{"DOCKER_AUTH_CONFIG=" + in}, "reg.example.com")
	v, ok := authConfigValue(got)
	if !ok {
		t.Fatal("DOCKER_AUTH_CONFIG was dropped, want ghcr.io kept")
	}
	if strings.Contains(v, "reg.example.com") || strings.Contains(v, `"Auths"`) {
		t.Errorf("DOCKER_AUTH_CONFIG = %s, want the supplied registry gone and one canonical auths field", v)
	}
	var cfg struct {
		Auths   map[string]json.RawMessage `json:"auths"`
		Proxies json.RawMessage            `json:"proxies"`
	}
	if err := json.Unmarshal([]byte(v), &cfg); err != nil {
		t.Fatal(err)
	}
	if _, ok := cfg.Auths["ghcr.io"]; !ok || len(cfg.Auths) != 1 || cfg.Proxies == nil {
		t.Errorf("auths = %v, proxies = %s, want only ghcr.io and the other fields kept", cfg.Auths, cfg.Proxies)
	}

	only := `{"auths":{},"AUTHS":{"reg.example.com":{"auth":"eA=="}}}`
	if _, ok := authConfigValue(withoutRegistryAuthConfig([]string{"DOCKER_AUTH_CONFIG=" + only}, "reg.example.com")); ok {
		t.Error("DOCKER_AUTH_CONFIG kept, want it dropped when only the supplied registry was left")
	}
}

func TestWithoutRegistryAuthConfig_AbsentIsUntouched(t *testing.T) {
	env := []string{"PATH=/bin"}
	if got := withoutRegistryAuthConfig(env, "reg.example.com"); strings.Join(got, "|") != "PATH=/bin" {
		t.Errorf("env = %q, want unchanged", got)
	}
}

// The login and the Compose child see DOCKER_AUTH_CONFIG without the supplied
// registry, and a request with no credentials sees it untouched.
func TestExecute_DockerAuthConfigDropsSuppliedRegistry(t *testing.T) {
	const operatorAuth = `{"auths":{"reg.example.com":{"auth":"eA=="},"ghcr.io":{"auth":"eg=="}}}`
	for _, tc := range []struct {
		name         string
		registryAuth *RegistryAuth
		wantReg      bool
	}{
		{"with credentials", &RegistryAuth{Server: "HTTPS://Reg.Example.com", Username: "alice", Password: "pw"}, false},
		{"without credentials", nil, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("TMPDIR", t.TempDir())
			t.Setenv("DOCKER_CONFIG", writeOperatorConfig(t, `{}`))
			t.Setenv("DOCKER_AUTH_CONFIG", operatorAuth)
			out := t.TempDir()
			binDir := t.TempDir()
			script := "#!/bin/sh\nif [ \"$1\" = login ]; then cat >/dev/null; printf '%s' \"$DOCKER_AUTH_CONFIG\" > \"$PORTWING_TEST_OUT/login-auth\"; exit 0; fi\nprintf '%s' \"$DOCKER_AUTH_CONFIG\" > \"$PORTWING_TEST_OUT/compose-auth\"\nexit 0\n"
			if err := os.WriteFile(filepath.Join(binDir, "docker"), []byte(script), 0o755); err != nil {
				t.Fatal(err)
			}
			t.Setenv("PORTWING_TEST_OUT", out)
			t.Setenv("PATH", binDir+string(filepath.ListSeparator)+os.Getenv("PATH"))
			cm := newIsolationManager(t, "app")

			resp, err := cm.Execute(t.Context(), ComposeRequest{StackName: "app", Operation: "up", Files: composeFile(), RegistryAuth: tc.registryAuth})
			if err != nil || !resp.Success {
				t.Fatalf("Execute = %+v, %v", resp, err)
			}
			seen := []string{"compose-auth"}
			if tc.registryAuth != nil {
				seen = append(seen, "login-auth")
			}
			for _, name := range seen {
				got := string(mustReadFile(t, filepath.Join(out, name)))
				if !tc.wantReg {
					if strings.Contains(got, "reg.example.com") || !strings.Contains(got, "ghcr.io") {
						t.Errorf("%s DOCKER_AUTH_CONFIG = %s, want the supplied registry gone and ghcr.io kept", name, got)
					}
				} else if got != operatorAuth {
					t.Errorf("%s DOCKER_AUTH_CONFIG = %s, want it untouched", name, got)
				}
			}
		})
	}
}

// Docker decodes config.json case-insensitively, so credential fields under
// another spelling are credential fields. Each variant must be merged, removed
// from the passthrough, and replaced by one canonical field.
func TestNewRegistryConfigDir_CredentialFieldVariantsAreMergedAndCanonical(t *testing.T) {
	t.Setenv("TMPDIR", t.TempDir())
	opDir := writeOperatorConfig(t, `{
  "credhelpers": {"reg.example.com": "operator-helper", "other.example.com": "other-helper"},
  "credHelpers": {"https://reg.example.com/": "operator-helper"},
  "Auths": {"reg.example.com": {"auth": "b3BlcjpvbGQ="}, "kept.example.com": {"auth": "a2VwdA=="}},
  "auths": {"old.example.com": {"auth": "b3A6cA=="}},
  "CREDSSTORE": "operator-store",
  "Proxies": {"default": {"httpProxy": "http://proxy.internal:3128"}}
}`)

	dir, cleanup, err := newRegistryConfigDir(t.TempDir(), opDir, "reg.example.com")
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()

	body := mustReadFile(t, filepath.Join(dir, "config.json"))
	var top map[string]json.RawMessage
	if err := json.Unmarshal(body, &top); err != nil {
		t.Fatal(err)
	}
	seen := map[string]int{}
	for key := range top {
		for _, canon := range []string{"auths", "credhelpers", "credsstore"} {
			if strings.EqualFold(key, canon) {
				seen[canon]++
				if key != map[string]string{"auths": "auths", "credhelpers": "credHelpers", "credsstore": "credsStore"}[canon] {
					t.Errorf("credential field emitted as %q, want the canonical spelling", key)
				}
			}
		}
	}
	for _, canon := range []string{"auths", "credhelpers", "credsstore"} {
		if seen[canon] != 1 {
			t.Errorf("config has %d spellings of %s, want exactly 1:\n%s", seen[canon], canon, body)
		}
	}

	cfg := decodeConfig(t, body)
	if cfg.CredsStore != "operator-store" {
		t.Errorf("credsStore = %q, want the variant's value kept", cfg.CredsStore)
	}
	if got := cfg.CredHelpers["other.example.com"]; got != "other-helper" {
		t.Errorf("credHelpers[other.example.com] = %q, want the lower-case variant's entry merged", got)
	}
	for _, key := range []string{"reg.example.com", "https://reg.example.com"} {
		if got, ok := cfg.CredHelpers[key]; !ok || got != "" {
			t.Errorf("credHelpers[%q] = %q (present %v), want the file-store override, not the operator helper", key, got, ok)
		}
	}
	if _, ok := cfg.CredHelpers["https://reg.example.com/"]; ok {
		t.Error("operator helper for the supplied registry survived through the credHelpers variant")
	}
	if _, ok := cfg.Auths["reg.example.com"]; ok {
		t.Error("operator credentials for the supplied registry came back through the Auths variant")
	}
	for _, key := range []string{"kept.example.com", "old.example.com"} {
		if _, ok := cfg.Auths[key]; !ok {
			t.Errorf("auths[%q] dropped, want other registries merged from every variant", key)
		}
	}
	if !strings.Contains(string(top["Proxies"]), "proxy.internal") {
		t.Error("an unknown field was not kept verbatim")
	}
}

func TestParseOperatorConfig_Shapes(t *testing.T) {
	for name, body := range map[string]string{
		"null":           `null`,
		"empty object":   `{}`,
		"null fields":    `{"Auths":null,"CredHelpers":null,"credsstore":null}`,
		"null then real": `{"auths":null,"Auths":{"a.example.com":{}}}`,
	} {
		if _, err := parseOperatorConfig([]byte(body)); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
	for name, body := range map[string]string{
		"array":            `[]`,
		"trailing":         `{} {}`,
		"null then object": `null {"auths":{}}`,
		"null then null":   `null null`,
		"truncated":        `{"auths":`,
		"bad store":        `{"credsStore":1}`,
		"bad auths":        `{"Auths":[]}`,
		"bad helpr":        `{"credhelpers":"x"}`,
	} {
		if _, err := parseOperatorConfig([]byte(body)); err == nil {
			t.Errorf("%s: want an error", name)
		}
	}
}

// The config handed to docker login carries no Docker Hub entry built from the
// raw request. Docker strips a trailing line ending from the password and can
// save an identity credential instead, so only what it saves is trustworthy.
func TestNewRegistryConfigDir_HubLoginWritesNoPreloadedAuth(t *testing.T) {
	t.Setenv("TMPDIR", t.TempDir())
	opDir := writeOperatorConfig(t, `{
  "credsStore": "operator-store",
  "auths": {"registry-1.docker.io": {"auth": "b3BlcjpvbGQ="}, "ghcr.io": {"auth": "Z2g="}},
  "credHelpers": {"registry-1.docker.io": "operator-helper"}
}`)

	dir, cleanup, err := newRegistryConfigDir(t.TempDir(), opDir, "registry-1.docker.io")
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()

	cfg := decodeConfig(t, mustReadFile(t, filepath.Join(dir, "config.json")))
	if len(cfg.Auths) != 1 {
		t.Errorf("auths = %v, want only the operator's ghcr.io entry", cfg.Auths)
	}
	if _, ok := cfg.Auths["ghcr.io"]; !ok {
		t.Error("auths for another registry were dropped")
	}
	for _, key := range registryConfigKeys("docker.io") {
		if got, ok := cfg.CredHelpers[key]; !ok || got != "" {
			t.Errorf("credHelpers[%q] = %q (present %v), want the file-store override", key, got, ok)
		}
	}
}

func TestNewRegistryConfigDir_NonHubLoginWritesNoPreloadedAuth(t *testing.T) {
	t.Setenv("TMPDIR", t.TempDir())
	dir, cleanup, err := newRegistryConfigDir(t.TempDir(), writeOperatorConfig(t, `{}`), "reg.example.com")
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	if cfg := decodeConfig(t, mustReadFile(t, filepath.Join(dir, "config.json"))); len(cfg.Auths) != 0 {
		t.Errorf("auths = %v, want docker login to be the only writer", cfg.Auths)
	}
}

// fakeHubLoginDocker installs a docker whose login adds PORTWING_TEST_ENTRY
// under the legacy hub key of the DOCKER_CONFIG it was given, keeping the rest
// of the file the way the real CLI does, and whose other invocations copy that config to compose-config.json
// in the returned directory.
func fakeHubLoginDocker(t *testing.T, entry string) (out string) {
	t.Helper()
	out = t.TempDir()
	binDir := t.TempDir()
	script := "#!/bin/sh\n" +
		"if [ \"$1\" = login ]; then\n" +
		"  cat > \"$PORTWING_TEST_OUT/login-stdin\"\n" +
		"  sed \"s#\\\"auths\\\":{#\\\"auths\\\":{\\\"https://index.docker.io/v1/\\\":$PORTWING_TEST_ENTRY,#\" \"$DOCKER_CONFIG/config.json\" > \"$DOCKER_CONFIG/config.json.new\"\n" +
		"  mv \"$DOCKER_CONFIG/config.json.new\" \"$DOCKER_CONFIG/config.json\"\n" +
		"  exit 0\n" +
		"fi\n" +
		"cp \"$DOCKER_CONFIG/config.json\" \"$PORTWING_TEST_OUT/compose-config.json\"\n" +
		"exit 0\n"
	if err := os.WriteFile(filepath.Join(binDir, "docker"), []byte(script), 0o755); err != nil { // #nosec G306 -- test stand-in must be executable.
		t.Fatal(err)
	}
	t.Setenv("PORTWING_TEST_OUT", out)
	t.Setenv("PORTWING_TEST_ENTRY", entry)
	t.Setenv("PATH", binDir+string(filepath.ListSeparator)+os.Getenv("PATH"))
	return out
}

// Compose looks credentials up under the literal domain of the image, so every
// Hub alias key must carry the entry docker login saved, verbatim: with the
// trailing newline stripped from the password, or an identity credential.
func TestExecute_HubLoginEntryIsCopiedToEveryAliasKey(t *testing.T) {
	stripped := base64.StdEncoding.EncodeToString([]byte("alice:pw"))
	raw := base64.StdEncoding.EncodeToString([]byte("alice:pw\n"))
	for _, tc := range []struct {
		name, server, password, entry string
	}{
		{"stripped password", "registry-1.docker.io", "pw\n", `{"auth":"` + stripped + `"}`},
		{"identity credential", "https://index.docker.io", "pw", `{"auth":"","identitytoken":"saved-identity"}`},
		{"bare docker.io", "docker.io", "pw", `{"auth":"` + stripped + `"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("TMPDIR", t.TempDir())
			t.Setenv("DOCKER_CONFIG", writeOperatorConfig(t, `{"auths":{"docker.io":{"auth":"b3BlcjpvbGQ="},"ghcr.io":{"auth":"Z2g="}}}`))
			out := fakeHubLoginDocker(t, tc.entry)
			cm := newIsolationManager(t, "app")

			resp, err := cm.Execute(t.Context(), ComposeRequest{
				StackName: "app", Operation: "up", Files: composeFile(),
				RegistryAuth: &RegistryAuth{Server: tc.server, Username: "alice", Password: tc.password},
			})
			if err != nil || !resp.Success {
				t.Fatalf("Execute = %+v, %v", resp, err)
			}

			cfg := decodeConfig(t, mustReadFile(t, filepath.Join(out, "compose-config.json")))
			for _, key := range dockerHubAuthKeys {
				got, ok := cfg.Auths[key]
				if !ok {
					t.Errorf("auths[%q] missing", key)
					continue
				}
				if string(got) != tc.entry {
					t.Errorf("auths[%q] = %s, want the entry docker saved, %s", key, got, tc.entry)
				}
				if strings.Contains(string(got), raw) {
					t.Errorf("auths[%q] carries the unstripped request password", key)
				}
			}
			if _, ok := cfg.Auths["ghcr.io"]; !ok {
				t.Error("auths for another registry were dropped")
			}
			for _, key := range registryConfigKeys("docker.io") {
				if got, ok := cfg.CredHelpers[key]; !ok || got != "" {
					t.Errorf("credHelpers[%q] = %q (present %v), want the file-store pin kept", key, got, ok)
				}
			}
		})
	}
}

// A login that saved nothing for Docker Hub leaves the config as it was.
func TestExecute_HubLoginThatSavedNothingCopiesNothing(t *testing.T) {
	t.Setenv("TMPDIR", t.TempDir())
	t.Setenv("DOCKER_CONFIG", writeOperatorConfig(t, `{}`))
	binDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(binDir, "docker"), []byte("#!/bin/sh\ncat >/dev/null\nexit 0\n"), 0o755); err != nil { // #nosec G306 -- test stand-in must be executable.
		t.Fatal(err)
	}
	t.Setenv("PATH", binDir+string(filepath.ListSeparator)+os.Getenv("PATH"))
	cm := newIsolationManager(t, "app")

	resp, err := cm.Execute(t.Context(), ComposeRequest{
		StackName: "app", Operation: "up", Files: composeFile(),
		RegistryAuth: &RegistryAuth{Server: "docker.io", Username: "alice", Password: "pw"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !resp.Success {
		t.Fatalf("Execute = %+v, want success", resp)
	}
}

// fakeCredHelperPath puts executable stand-ins for the named binaries on a PATH
// of their own and returns nothing else on it.
func fakeCredHelperPath(t *testing.T, names ...string) {
	t.Helper()
	bin := t.TempDir()
	for _, name := range names {
		if err := os.WriteFile(filepath.Join(bin, name), []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil { // #nosec G306 -- test stand-in must be executable.
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", bin)
}

// wantDetectedStore is what the Docker CLI's own detection picks on this host
// when the platform helper (and, on Linux, optionally pass) is on PATH.
func wantDetectedStore(t *testing.T, withPass bool) string {
	t.Helper()
	switch runtime.GOOS {
	case "darwin":
		return "osxkeychain"
	case "linux":
		if withPass {
			return "pass"
		}
		return "secretservice"
	default:
		t.Skip("no unix host credential helper detection on " + runtime.GOOS)
		return ""
	}
}

func platformHelperBinary(withPass bool) []string {
	switch runtime.GOOS {
	case "darwin":
		return []string{"docker-credential-osxkeychain"}
	case "linux":
		if withPass {
			return []string{"pass", "docker-credential-pass"}
		}
		return []string{"docker-credential-secretservice"}
	}
	return nil
}

// A config with no credential state lets the CLI auto-select the host helper
// for every registry. The copy always has a credHelpers override, which turns
// that off, so the detected helper is written into credsStore and only the
// supplied registry is pinned to the file store.
func TestNewRegistryConfigDir_KeepsDetectedHostCredentialHelper(t *testing.T) {
	for _, withPass := range []bool{false, true} {
		if withPass && runtime.GOOS != "linux" {
			continue
		}
		t.Run(map[bool]string{false: "platform default", true: "pass"}[withPass], func(t *testing.T) {
			t.Setenv("TMPDIR", t.TempDir())
			want := wantDetectedStore(t, withPass)
			fakeCredHelperPath(t, platformHelperBinary(withPass)...)

			dir, cleanup, err := newRegistryConfigDir(t.TempDir(), writeOperatorConfig(t, `{}`), "reg.example.com")
			if err != nil {
				t.Fatal(err)
			}
			defer cleanup()
			cfg := decodeConfig(t, mustReadFile(t, filepath.Join(dir, "config.json")))
			if cfg.CredsStore != want {
				t.Errorf("credsStore = %q, want the detected %q", cfg.CredsStore, want)
			}
			for _, key := range []string{"reg.example.com", "https://reg.example.com"} {
				if got, ok := cfg.CredHelpers[key]; !ok || got != "" {
					t.Errorf("credHelpers[%q] = %q (present %v), want the file-store pin for the supplied registry", key, got, ok)
				}
			}
		})
	}
}

func TestNewRegistryConfigDir_NoDetectedStoreWhenHelperMissingOrConfigured(t *testing.T) {
	t.Setenv("TMPDIR", t.TempDir())
	helper := platformHelperBinary(false)
	if helper == nil {
		t.Skip("no unix host credential helper detection on " + runtime.GOOS)
	}
	for name, tc := range map[string]struct {
		body     string
		binaries []string
		want     string
	}{
		"helper not installed":         {body: `{}`, want: ""},
		"operator credsStore wins":     {body: `{"credsStore":"operator-store"}`, binaries: helper, want: "operator-store"},
		"operator auths, as the CLI":   {body: `{"auths":{"old.example.com":{"auth":"x"}}}`, binaries: helper, want: ""},
		"operator helpers, as the CLI": {body: `{"credHelpers":{"old.example.com":"h"}}`, binaries: helper, want: ""},
	} {
		t.Run(name, func(t *testing.T) {
			fakeCredHelperPath(t, tc.binaries...)
			dir, cleanup, err := newRegistryConfigDir(t.TempDir(), writeOperatorConfig(t, tc.body), "reg.example.com")
			if err != nil {
				t.Fatal(err)
			}
			defer cleanup()
			if got := decodeConfig(t, mustReadFile(t, filepath.Join(dir, "config.json"))).CredsStore; got != tc.want {
				t.Errorf("credsStore = %q, want %q", got, tc.want)
			}
		})
	}
}

// fakeSavingDocker installs a docker whose login saves PORTWING_TEST_ENTRY
// under the server it was given (its last argument), keeping the rest of the
// file, and whose other invocations copy the config to compose-config.json in
// the returned directory. The config must already carry an auths entry.
func fakeSavingDocker(t *testing.T, entry string) (out string) {
	t.Helper()
	out = t.TempDir()
	binDir := t.TempDir()
	script := "#!/bin/sh\n" +
		"if [ \"$1\" = login ]; then\n" +
		"  for last; do :; done\n" +
		"  cat >/dev/null\n" +
		"  sed \"s#\\\"auths\\\":{#\\\"auths\\\":{\\\"$last\\\":$PORTWING_TEST_ENTRY,#\" \"$DOCKER_CONFIG/config.json\" > \"$DOCKER_CONFIG/config.json.new\"\n" +
		"  mv \"$DOCKER_CONFIG/config.json.new\" \"$DOCKER_CONFIG/config.json\"\n" +
		"  exit 0\n" +
		"fi\n" +
		"cp \"$DOCKER_CONFIG/config.json\" \"$PORTWING_TEST_OUT/compose-config.json\"\n" +
		"exit 0\n"
	if err := os.WriteFile(filepath.Join(binDir, "docker"), []byte(script), 0o755); err != nil { // #nosec G306 -- test stand-in must be executable.
		t.Fatal(err)
	}
	t.Setenv("PORTWING_TEST_OUT", out)
	t.Setenv("PORTWING_TEST_ENTRY", entry)
	t.Setenv("PATH", binDir+string(filepath.ListSeparator)+os.Getenv("PATH"))
	return out
}

const spellingTestEntry = `{"auth":"YWxpY2U6cHc="}`

type decodedConfig struct {
	Auths       map[string]json.RawMessage `json:"auths"`
	CredsStore  string                     `json:"credsStore"`
	CredHelpers map[string]string          `json:"credHelpers"`
}

// runSpellingRequest runs a request with registryAuth against the saving fake
// docker and returns the config Compose ran with. seed writes files into the
// stack directory before the request.
func runSpellingRequest(t *testing.T, req ComposeRequest, seed map[string]string) decodedConfig {
	t.Helper()
	t.Setenv("TMPDIR", t.TempDir())
	t.Setenv("DOCKER_CONFIG", writeOperatorConfig(t, `{"credsStore":"operator-store","auths":{"ghcr.io":{"auth":"Z2g="}}}`))
	out := fakeSavingDocker(t, spellingTestEntry)
	cm := newIsolationManager(t, "app")
	for name, body := range seed {
		if err := os.WriteFile(filepath.Join(cm.stacksDir, "app", name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	req.StackName = "app"
	resp, err := cm.Execute(t.Context(), req)
	if err != nil || !resp.Success {
		t.Fatalf("Execute = %+v, %v", resp, err)
	}
	var cfg decodedConfig
	if err := json.Unmarshal(mustReadFile(t, filepath.Join(out, "compose-config.json")), &cfg); err != nil {
		t.Fatal(err)
	}
	if cfg.CredsStore != "operator-store" {
		t.Errorf("credsStore = %q, want operator-store kept", cfg.CredsStore)
	}
	if _, ok := cfg.Auths["ghcr.io"]; !ok {
		t.Error("auths for another registry were dropped")
	}
	return cfg
}

// wantSpellingKeys checks that the config carries the file-store pin and the
// saved login under each key.
func wantSpellingKeys(t *testing.T, cfg decodedConfig, keys ...string) {
	t.Helper()
	for _, key := range keys {
		if got, ok := cfg.CredHelpers[key]; !ok || got != "" {
			t.Errorf("credHelpers[%q] = %q (present %v), want the file-store pin", key, got, ok)
		}
		if got := string(cfg.Auths[key]); got != spellingTestEntry {
			t.Errorf("auths[%q] = %s, want the saved entry %s", key, got, spellingTestEntry)
		}
	}
}

func TestExecute_MixedCaseImageHostGetsPinAndLogin(t *testing.T) {
	cfg := runSpellingRequest(t, ComposeRequest{
		Operation:    "up",
		Files:        map[string]string{"compose.yaml": "name: app\nservices:\n  web:\n    image: Reg.Example.COM/team/app:1\n"},
		RegistryAuth: &RegistryAuth{Server: "reg.example.com", Username: "alice", Password: "pw"},
	}, nil)
	wantSpellingKeys(t, cfg, "reg.example.com", "Reg.Example.COM")
	for _, key := range []string{"https://Reg.Example.COM", "http://Reg.Example.COM"} {
		if got, ok := cfg.CredHelpers[key]; !ok || got != "" {
			t.Errorf("credHelpers[%q] = %q (present %v), want the file-store pin", key, got, ok)
		}
	}
}

func TestExecute_ServerSpellingAloneCoversTheImageHost(t *testing.T) {
	cfg := runSpellingRequest(t, ComposeRequest{
		Operation:    "up",
		Files:        composeFile(),
		RegistryAuth: &RegistryAuth{Server: "Reg.Example.COM", Username: "alice", Password: "pw"},
	}, nil)
	wantSpellingKeys(t, cfg, "reg.example.com", "Reg.Example.COM")
}

func TestExecute_HostOnlyInEnvVarsIsCovered(t *testing.T) {
	cfg := runSpellingRequest(t, ComposeRequest{
		Operation:    "up",
		Files:        map[string]string{"compose.yaml": "name: app\nservices:\n  web:\n    image: ${REGISTRY}/team/app:1\n"},
		EnvVars:      map[string]string{"REGISTRY": "Reg.Example.COM"},
		RegistryAuth: &RegistryAuth{Server: "reg.example.com", Username: "alice", Password: "pw"},
	}, nil)
	wantSpellingKeys(t, cfg, "reg.example.com", "Reg.Example.COM")
}

// An image written ${HOST}:${PORT}/app has no file holding the whole address,
// so the host found on its own is paired with the server's port.
func TestExecute_HostAndPortInSeparateVariablesAreCovered(t *testing.T) {
	cfg := runSpellingRequest(t, ComposeRequest{
		Operation: "up",
		Files:     map[string]string{"compose.yaml": "name: app\nservices:\n  web:\n    image: ${REGISTRY_HOST}:${REGISTRY_PORT}/team/app:1\n"},
		EnvVars: map[string]string{
			"REGISTRY_HOST": "Reg.Example.COM",
			"REGISTRY_PORT": "5000",
		},
		RegistryAuth: &RegistryAuth{Server: "reg.example.com:5000", Username: "alice", Password: "pw"},
	}, nil)
	wantSpellingKeys(t, cfg, "reg.example.com:5000", "Reg.Example.COM:5000")
	for _, key := range []string{"https://Reg.Example.COM:5000", "http://Reg.Example.COM:5000"} {
		if got, ok := cfg.CredHelpers[key]; !ok || got != "" {
			t.Errorf("credHelpers[%q] = %q (present %v), want the file-store pin", key, got, ok)
		}
	}
}

// Reading the stack's files is best effort: a stacks directory that can't be
// opened contributes nothing and doesn't fail the request.
func TestStackRegistryTexts_UnopenableStacksDirYieldsNothing(t *testing.T) {
	cm := &ComposeManager{stacksDir: filepath.Join(t.TempDir(), "missing")}
	if texts := cm.stackRegistryTexts(ComposeRequest{StackName: "app"}); texts != nil {
		t.Fatalf("stackRegistryTexts = %q, want nothing", texts)
	}
}

func TestSplitRegistryPort(t *testing.T) {
	for _, tc := range []struct {
		server, host, port string
		ok                 bool
	}{
		{"reg.example.com:5000", "reg.example.com", "5000", true},
		{"reg.example.com", "", "", false},
		{"reg.example.com:", "", "", false},
		{":5000", "", "", false},
		{"reg.example.com:50a0", "", "", false},
		{"", "", "", false},
	} {
		host, port, ok := splitRegistryPort(tc.server)
		if host != tc.host || port != tc.port || ok != tc.ok {
			t.Errorf("splitRegistryPort(%q) = %q, %q, %v; want %q, %q, %v", tc.server, host, port, ok, tc.host, tc.port, tc.ok)
		}
	}
}

func TestExecute_HostOnlyInOnDiskComposeFileIsCovered(t *testing.T) {
	cfg := runSpellingRequest(t, ComposeRequest{
		Operation:    "pull",
		RegistryAuth: &RegistryAuth{Server: "reg.example.com", Username: "alice", Password: "pw"},
	}, map[string]string{"compose.yaml": "name: app\nservices:\n  web:\n    image: Reg.Example.COM/team/app:1\n"})
	wantSpellingKeys(t, cfg, "reg.example.com", "Reg.Example.COM")
}

func TestExecute_HostOnlyInSentDockerfileIsCovered(t *testing.T) {
	cfg := runSpellingRequest(t, ComposeRequest{
		Operation: "up",
		Files: map[string]string{
			"compose.yaml": "name: app\nservices:\n  web:\n    build: .\n",
			"Dockerfile":   "FROM Reg.Example.COM/base/os:2\n",
		},
		RegistryAuth: &RegistryAuth{Server: "reg.example.com", Username: "alice", Password: "pw"},
	}, nil)
	wantSpellingKeys(t, cfg, "reg.example.com", "Reg.Example.COM")
}

func TestExecute_MixedCaseHubAliasGetsPinAndLogin(t *testing.T) {
	cfg := runSpellingRequest(t, ComposeRequest{
		Operation:    "up",
		Files:        map[string]string{"compose.yaml": "name: app\nservices:\n  web:\n    image: Index.Docker.IO/library/nginx:1\n"},
		RegistryAuth: &RegistryAuth{Server: "docker.io", Username: "alice", Password: "pw"},
	}, nil)
	wantSpellingKeys(t, cfg, "Index.Docker.IO")
}

// An all-lowercase request writes only the keys it always did.
func TestExecute_LowercaseRequestAddsNoExtraKeys(t *testing.T) {
	cfg := runSpellingRequest(t, ComposeRequest{
		Operation:    "up",
		Files:        map[string]string{"compose.yaml": "name: app\nservices:\n  web:\n    image: reg.example.com/team/app:1\n"},
		RegistryAuth: &RegistryAuth{Server: "reg.example.com", Username: "alice", Password: "pw"},
	}, nil)
	if len(cfg.CredHelpers) != 3 {
		t.Errorf("credHelpers = %v, want exactly the three server keys", cfg.CredHelpers)
	}
	for _, key := range registryConfigKeys("reg.example.com") {
		if _, ok := cfg.CredHelpers[key]; !ok {
			t.Errorf("credHelpers missing %q", key)
		}
	}
	if len(cfg.Auths) != 2 {
		t.Errorf("auths = %v, want ghcr.io and reg.example.com only", cfg.Auths)
	}
}

// A stack with no compose or env files and nothing sent doesn't fail the
// request, and only the server's own spelling is covered.
func TestExecute_EmptyStackDirStillCoversServerSpelling(t *testing.T) {
	cfg := runSpellingRequest(t, ComposeRequest{
		Operation:    "down",
		RegistryAuth: &RegistryAuth{Server: "Reg.Example.COM", Username: "alice", Password: "pw"},
	}, nil)
	wantSpellingKeys(t, cfg, "reg.example.com", "Reg.Example.COM")
}

func TestRegistryHostSpellings(t *testing.T) {
	var manyText strings.Builder
	for i := range 40 {
		// 40 distinct spellings: bit n of i upper-cases one letter of the host.
		host := []byte("reg.example.com")
		for bit, at := range []int{0, 1, 2, 4, 5, 6} {
			if i&(1<<bit) != 0 {
				host[at] -= 'a' - 'A'
			}
		}
		manyText.WriteString("image: " + string(host) + "/app\n")
	}

	for _, tc := range []struct {
		name, server string
		texts        []string
		want         []string
	}{
		{"image host", "reg.example.com", []string{"image: Reg.Example.COM/team/app:1\n"}, []string{"Reg.Example.COM"}},
		{"lowercase only", "reg.example.com", []string{"image: reg.example.com/team/app:1\n"}, nil},
		{"deduplicated and sorted", "reg.example.com", []string{"REG.example.com/a", "Reg.example.com/b", "REG.example.com/c"}, []string{"REG.example.com", "Reg.example.com"}},
		{"across texts", "reg.example.com", []string{"Reg.example.com", "REG.example.com"}, []string{"REG.example.com", "Reg.example.com"}},
		{"port", "reg.example.com:5000", []string{"image: REG.example.com:5000/app\n"}, []string{"REG.example.com:5000"}},
		// The host and the port can sit in different variables, so the host
		// alone is paired with the port. An extra key for the same registry is
		// harmless; a missing one drops the request's login.
		{"host paired with the port", "reg.example.com:5000", []string{"image: Reg.Example.COM/app\n"}, []string{"Reg.Example.COM:5000"}},
		{"host and port in separate variables", "reg.example.com:5000", []string{"REGISTRY_HOST=Reg.Example.COM\nREGISTRY_PORT=5000\n"}, []string{"Reg.Example.COM:5000"}},
		{"port form and host form deduplicate", "reg.example.com:5000", []string{"Reg.Example.COM:5000 Reg.Example.COM"}, []string{"Reg.Example.COM:5000"}},
		{"lowercase host with a port is already covered", "reg.example.com:5000", []string{"image: reg.example.com/app\n"}, nil},
		{"non-numeric suffix is not a port", "reg.example.com:abc", []string{"image: Reg.Example.COM/app\n"}, nil},
		{"trailing colon is not a port", "reg.example.com:", []string{"image: Reg.Example.COM/app\n"}, nil},
		{"interpolation default", "reg.example.com", []string{"image: ${REGISTRY:-Reg.Example.COM}/app\n"}, []string{"Reg.Example.COM"}},
		{"raw server", "reg.example.com", []string{"HTTPS://Reg.Example.COM"}, []string{"Reg.Example.COM"}},
		{"hub index alias", "docker.io", []string{"image: Index.Docker.IO/library/nginx\n"}, []string{"Docker.IO", "Index.Docker.IO"}},
		{"hub registry alias", "docker.io", []string{"image: Registry-1.Docker.io/library/redis\n"}, []string{"Docker.io", "Registry-1.Docker.io"}},
		{"multi-byte text before the match", "reg.example.com", []string{"# é世界 Ü\nimage: Reg.Example.COM/app\n"}, []string{"Reg.Example.COM"}},
		{"kelvin sign lookalike", "kreg.example.com", []string{"image: Kreg.example.com/app\n"}, nil},
		{"no text", "reg.example.com", nil, nil},
		{"empty server", "", []string{"anything"}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			texts := make([][]byte, len(tc.texts))
			for i, s := range tc.texts {
				texts[i] = []byte(s)
			}
			got := registryHostSpellings(tc.server, texts...)
			if !slices.Equal(got, tc.want) {
				t.Fatalf("registryHostSpellings = %q, want %q", got, tc.want)
			}
			for _, s := range got {
				if normalizeRegistryServer(s) != tc.server {
					t.Errorf("spelling %q normalizes to %q, want %q", s, normalizeRegistryServer(s), tc.server)
				}
				if s == strings.ToLower(s) {
					t.Errorf("spelling %q is the lowercase form", s)
				}
			}
		})
	}

	t.Run("capped at 32", func(t *testing.T) {
		got := registryHostSpellings("reg.example.com", []byte(manyText.String()))
		if len(got) != maxRegistryHostSpellings {
			t.Fatalf("len = %d, want %d", len(got), maxRegistryHostSpellings)
		}
		if !slices.IsSorted(got) {
			t.Errorf("not sorted: %q", got)
		}
	})
}

func TestNewRegistryConfigDir_HostSpellingsGetThePin(t *testing.T) {
	t.Setenv("TMPDIR", t.TempDir())
	dir, cleanup, err := newRegistryConfigDir(t.TempDir(), writeOperatorConfig(t, `{"credsStore":"s"}`), "reg.example.com", "Reg.Example.COM", "Other.Example.COM")
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	cfg := decodeConfig(t, mustReadFile(t, filepath.Join(dir, "config.json")))
	if cfg.CredsStore != "s" {
		t.Errorf("credsStore = %q, want s kept", cfg.CredsStore)
	}
	for _, key := range []string{
		"reg.example.com", "https://reg.example.com", "http://reg.example.com",
		"Reg.Example.COM", "https://Reg.Example.COM", "http://Reg.Example.COM",
	} {
		if got, ok := cfg.CredHelpers[key]; !ok || got != "" {
			t.Errorf("credHelpers[%q] = %q (present %v), want the file-store pin", key, got, ok)
		}
	}
	for key := range cfg.CredHelpers {
		if strings.Contains(strings.ToLower(key), "other") {
			t.Errorf("credHelpers carries a spelling of another registry: %q", key)
		}
	}
	if len(cfg.CredHelpers) != 6 {
		t.Errorf("credHelpers = %v, want six keys", cfg.CredHelpers)
	}
}

func TestCopyRegistryLogin_Spellings(t *testing.T) {
	entry := `{"auth":"YWxpY2U6cHc="}`

	t.Run("copied verbatim to the spelling", func(t *testing.T) {
		dir := writeHubConfig(t, `{"auths":{"ghcr.io":{"auth":"Z2g="},"reg.example.com":`+entry+`}}`)
		if err := copyRegistryLogin(dir, "reg.example.com", []string{"Reg.Example.COM", "Not.Related.Com"}); err != nil {
			t.Fatal(err)
		}
		cfg := decodeConfig(t, mustReadFile(t, filepath.Join(dir, "config.json")))
		for _, key := range []string{"reg.example.com", "Reg.Example.COM"} {
			if got := string(cfg.Auths[key]); got != entry {
				t.Errorf("auths[%q] = %s, want %s", key, got, entry)
			}
		}
		if got := string(cfg.Auths["ghcr.io"]); got != `{"auth":"Z2g="}` {
			t.Errorf("another registry's entry changed: %s", got)
		}
		if _, ok := cfg.Auths["Not.Related.Com"]; ok {
			t.Error("a spelling of another registry was written")
		}
	})

	t.Run("entry saved under a scheme key", func(t *testing.T) {
		dir := writeHubConfig(t, `{"auths":{"https://reg.example.com":`+entry+`}}`)
		if err := copyRegistryLogin(dir, "reg.example.com", []string{"Reg.Example.COM"}); err != nil {
			t.Fatal(err)
		}
		cfg := decodeConfig(t, mustReadFile(t, filepath.Join(dir, "config.json")))
		if got := string(cfg.Auths["Reg.Example.COM"]); got != entry {
			t.Errorf("auths[Reg.Example.COM] = %s, want %s", got, entry)
		}
	})

	t.Run("no saved entry leaves the file untouched", func(t *testing.T) {
		dir := writeHubConfig(t, `{"auths":{"ghcr.io":{"auth":"Z2g="}}}`)
		before := mustReadFile(t, filepath.Join(dir, "config.json"))
		if err := copyRegistryLogin(dir, "reg.example.com", []string{"Reg.Example.COM"}); err != nil {
			t.Fatal(err)
		}
		if after := mustReadFile(t, filepath.Join(dir, "config.json")); !bytes.Equal(before, after) {
			t.Errorf("config changed:\n%s\n%s", before, after)
		}
	})

	t.Run("hub spelling joins the alias keys", func(t *testing.T) {
		dir := writeHubConfig(t, `{"auths":{"`+dockerHubConfigKey+`":`+entry+`}}`)
		if err := copyRegistryLogin(dir, "docker.io", []string{"Index.Docker.IO"}); err != nil {
			t.Fatal(err)
		}
		cfg := decodeConfig(t, mustReadFile(t, filepath.Join(dir, "config.json")))
		for _, key := range append([]string{"Index.Docker.IO"}, dockerHubAuthKeys...) {
			if got := string(cfg.Auths[key]); got != entry {
				t.Errorf("auths[%q] = %s, want %s", key, got, entry)
			}
		}
	})
}

func TestStackRegistryTexts(t *testing.T) {
	cm := newIsolationManager(t, "app")
	dir := filepath.Join(cm.stacksDir, "app")
	// The helper seeds a compose file for Execute. These cases start empty.
	if err := os.Remove(filepath.Join(dir, "compose.yaml")); err != nil {
		t.Fatal(err)
	}
	write := func(name, body string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	t.Run("empty directory contributes nothing", func(t *testing.T) {
		if got := cm.stackRegistryTexts(ComposeRequest{StackName: "app"}); len(got) != 0 {
			t.Fatalf("texts = %q, want none", got)
		}
	})

	t.Run("only the first base and override file are read", func(t *testing.T) {
		write("compose.yaml", "first")
		write("docker-compose.yml", "stale")
		write("compose.override.yml", "override")
		write("docker-compose.override.yml", "stale override")
		write(".env", "dotenv")
		got := cm.stackRegistryTexts(ComposeRequest{StackName: "app", Files: map[string]string{"compose.yaml": "x", "missing.txt": "y"}})
		var joined []string
		for _, g := range got {
			joined = append(joined, string(g))
		}
		want := []string{"first", "override", "dotenv"}
		if !slices.Equal(joined, want) {
			t.Fatalf("texts = %q, want %q", joined, want)
		}
	})
}

// scratchLeftovers lists what is left in the private scratch root under the
// temp dir tmp once a request is done. The root itself stays, empty: request
// registry configs are created inside it.
func scratchLeftovers(tmp string) []os.DirEntry {
	entries, _ := os.ReadDir(filepath.Join(tmp, composeScratchDir))
	return entries
}
