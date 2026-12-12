// SPDX-License-Identifier: MIT

package docker

import (
	"encoding/json"
	"os"
	"os/user"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestParseOperatorConfig_MalformedKeyOrTail(t *testing.T) {
	for name, body := range map[string]string{
		"non-string key":      `{"a":1,5:2}`,
		"object never closed": `{"a":1`,
		"wrong closing mark":  `{"a":1]`,
	} {
		_, err := parseOperatorConfig([]byte(body))
		if err == nil || !strings.Contains(err.Error(), "parsing docker config") {
			t.Errorf("%s: err = %v, want a parsing error", name, err)
		}
	}
}

func TestOperatorConfigMarshal_PanicsOnUndecodedAuthEntry(t *testing.T) {
	op := newOperatorConfig()
	op.auths["reg.example.com"] = json.RawMessage(`{`)
	defer func() {
		if recover() == nil {
			t.Fatal("marshal encoded an auths entry that is not valid JSON")
		}
	}()
	op.marshal()
}

// With HOME unset Docker falls back to the account's home from the user
// database, so the agent does too. Only an account with no usable home gives
// no config dir.
func TestOperatorDockerConfigDir_NoHomeDirectory(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("home lookup uses USERPROFILE on windows")
	}
	t.Setenv("DOCKER_CONFIG", "")
	t.Setenv("HOME", "")
	want := ""
	if u, err := user.Current(); err == nil && filepath.IsAbs(u.HomeDir) {
		want = filepath.Join(u.HomeDir, ".docker")
	}
	if got := operatorDockerConfigDir(); got != want {
		t.Fatalf("operatorDockerConfigDir = %q, want %q with no DOCKER_CONFIG and no HOME", got, want)
	}
}

func TestNewRegistryConfigDir_OperatorConfigNotReadable(t *testing.T) {
	opDir := t.TempDir()
	// A directory where the file should be fails the read with something other
	// than not-exist, which must not be treated as "no operator config".
	if err := os.Mkdir(filepath.Join(opDir, "config.json"), 0o750); err != nil {
		t.Fatal(err)
	}
	tmp := t.TempDir()
	t.Setenv("TMPDIR", tmp)

	dir, cleanup, err := newRegistryConfigDir(opDir, "reg.example.com")
	if err == nil || !strings.Contains(err.Error(), "reading docker config") {
		t.Fatalf("err = %v, want a reading error", err)
	}
	if dir != "" || cleanup != nil {
		t.Fatalf("got dir %q, cleanup set %v, want neither on error", dir, cleanup != nil)
	}
	if left, _ := os.ReadDir(tmp); len(left) != 0 {
		t.Fatalf("temp dir left %d entries behind", len(left))
	}
}

func TestNewRegistryConfigDir_TempDirUnavailable(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("TMPDIR is not the temp dir on windows")
	}
	t.Setenv("TMPDIR", filepath.Join(t.TempDir(), "missing"))

	_, cleanup, err := newRegistryConfigDir("", "reg.example.com")
	if err == nil || !strings.Contains(err.Error(), "creating request docker config") {
		t.Fatalf("err = %v, want a creating error", err)
	}
	if cleanup != nil {
		t.Fatal("cleanup returned alongside an error")
	}
}

func writeHubConfig(t *testing.T, body string) (dir string) {
	t.Helper()
	dir = t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "config.json"), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestCopyHubLogin_MissingConfig(t *testing.T) {
	err := copyRegistryLogin(t.TempDir(), "docker.io", nil)
	if err == nil || !strings.Contains(err.Error(), "reading request docker config") {
		t.Fatalf("err = %v, want a reading error", err)
	}
}

func TestCopyHubLogin_MalformedConfig(t *testing.T) {
	dir := writeHubConfig(t, `{"auths":`)
	if err := copyRegistryLogin(dir, "docker.io", nil); err == nil {
		t.Fatal("copyRegistryLogin accepted a config that is not valid JSON")
	}
}

// docker login can save the entry under a spelling of the Hub host other than
// the legacy key, and every Hub key must still carry it.
func TestCopyHubLogin_EntrySavedUnderAliasKey(t *testing.T) {
	entry := `{"auth":"b3A6cA=="}`
	dir := writeHubConfig(t, `{"auths":{"ghcr.io":{"auth":"Z2g="},"registry-1.docker.io":`+entry+`}}`)

	if err := copyRegistryLogin(dir, "docker.io", nil); err != nil {
		t.Fatal(err)
	}

	cfg := decodeConfig(t, mustReadFile(t, filepath.Join(dir, "config.json")))
	for _, key := range dockerHubAuthKeys {
		if got := string(cfg.Auths[key]); got != entry {
			t.Errorf("auths[%q] = %s, want %s", key, got, entry)
		}
	}
	if _, ok := cfg.Auths["ghcr.io"]; !ok {
		t.Error("auths for another registry were dropped")
	}
}

func TestCopyHubLogin_ConfigNotWritable(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("needs a non-root user on a platform that enforces file modes")
	}
	dir := writeHubConfig(t, `{"auths":{"docker.io":{"auth":"b3A6cA=="}}}`)
	if err := os.Chmod(filepath.Join(dir, "config.json"), 0o400); err != nil {
		t.Fatal(err)
	}

	err := copyRegistryLogin(dir, "docker.io", nil)
	if err == nil || !strings.Contains(err.Error(), "writing request docker config") {
		t.Fatalf("err = %v, want a writing error", err)
	}
}

func TestExecute_MalformedOperatorConfigFailsRegistryLogin(t *testing.T) {
	t.Setenv("TMPDIR", t.TempDir())
	t.Setenv("DOCKER_CONFIG", writeOperatorConfig(t, `{"auths":`))
	cm := newIsolationManager(t, "app")

	resp, err := cm.Execute(t.Context(), ComposeRequest{
		StackName: "app", Operation: "up", Files: composeFile(),
		RegistryAuth: &RegistryAuth{Server: "reg.example.com", Username: "alice", Password: "pw"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if resp.Success || !strings.HasPrefix(resp.Error, "registry login: parsing docker config") {
		t.Fatalf("Execute = %+v, want a registry login failure naming the config", resp)
	}
}

// A login that leaves the request's config unreadable fails the request
// rather than pulling with credentials Portwing can't account for.
func TestExecute_HubLoginLeavingBrokenConfigFailsRequest(t *testing.T) {
	t.Setenv("TMPDIR", t.TempDir())
	t.Setenv("DOCKER_CONFIG", writeOperatorConfig(t, `{}`))
	binDir := t.TempDir()
	script := "#!/bin/sh\ncat >/dev/null\nprintf '{' > \"$DOCKER_CONFIG/config.json\"\nexit 0\n"
	if err := os.WriteFile(filepath.Join(binDir, "docker"), []byte(script), 0o755); err != nil { // #nosec G306 -- test stand-in must be executable.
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
	if resp.Success || !strings.HasPrefix(resp.Error, "registry login: parsing docker config") {
		t.Fatalf("Execute = %+v, want a registry login failure naming the config", resp)
	}
}
