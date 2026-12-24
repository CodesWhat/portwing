// SPDX-License-Identifier: MIT

package docker

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/codeswhat/portwing/internal/sandbox"
)

// dockerTrustFixture is a Docker config dir, a PATH holding a fake docker script that
// records every launch, and a stacks dir.
type dockerTrustFixture struct {
	cfg, bin, rec, stacks string
}

func newDockerTrustFixture(t *testing.T) *dockerTrustFixture {
	t.Helper()
	e := newPolicyEnv(t)
	f := &dockerTrustFixture{cfg: e.cfg, bin: e.bin, rec: t.TempDir(), stacks: t.TempDir()}
	f.writeDocker(t, "")
	return f
}

// writeDocker replaces the fake docker with a new file (a new inode), whose
// content carries marker so the size can differ too.
func (f *dockerTrustFixture) writeDocker(t *testing.T, marker string) {
	t.Helper()
	script := "#!/bin/sh\n" +
		"printf '%s\\n' \"$0 $*\" >> '" + f.rec + "/calls'\n" +
		"printf '%s' \"$DOCKER_CONFIG\" > '" + f.rec + "/config'\n" +
		"if [ \"$1\" = compose ]; then echo 'Docker Compose version v5.8.1'; fi\n" +
		"# " + marker + "\n"
	path := filepath.Join(f.bin, "docker")
	next := path + ".new"
	if err := os.WriteFile(next, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(next, path); err != nil {
		t.Fatal(err)
	}
}

func (f *dockerTrustFixture) calls(t *testing.T) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(f.rec, "calls"))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
	return string(b)
}

// manager builds a plugin-mode manager the way NewComposeManager pins it, with
// no probe run.
func (f *dockerTrustFixture) manager(t *testing.T) *ComposeManager {
	t.Helper()
	cm := &ComposeManager{stacksDir: f.stacks, composeBin: "docker", isV2: true}
	cm.initTrust()
	cm.pinDocker()
	if cm.distrust != "" || cm.trust.dockerErr != nil {
		t.Fatalf("fixture manager is not trusted: %q, %v", cm.distrust, cm.trust.dockerErr)
	}
	return cm
}

func (f *dockerTrustFixture) config(t *testing.T, body string) {
	t.Helper()
	mkfile(t, filepath.Join(f.cfg, "config.json"), []byte(body), 0o600)
}

func appStack(t *testing.T, f *dockerTrustFixture) {
	t.Helper()
	mkStack(t, filepath.Join(f.stacks, "app"))
}

// P3-1: a plugin search order nobody can vouch for is a trust refusal before
// any docker process starts.
func TestComposeRefusesAnIndeterminatePluginOrder(t *testing.T) {
	for name, body := range map[string]string{
		"relative extra dir": `{"cliPluginsExtraDirs":["plugins"]}`,
		"unparseable config": `{`,
	} {
		t.Run(name, func(t *testing.T) {
			f := newDockerTrustFixture(t)
			appStack(t, f)
			f.config(t, body)
			cm := NewComposeManager(f.stacks, "v1.45", "")
			if !strings.Contains(cm.distrust, "plugin search order") {
				t.Fatalf("distrust = %q, want the plugin search order named", cm.distrust)
			}
			if got := f.calls(t); got != "" {
				t.Fatalf("docker ran before the refusal: %q", got)
			}
			resp, err := cm.Execute(t.Context(), ComposeRequest{StackName: "app", Operation: "up"})
			if err != nil {
				t.Fatal(err)
			}
			if resp.Success || !strings.Contains(resp.Error, "Compose is refused") {
				t.Fatalf("resp = %+v, want a Compose refusal", resp)
			}
			if got := f.calls(t); got != "" {
				t.Fatalf("docker ran for a refused operation: %q", got)
			}
		})
	}
}

// An absolute extra dir is a determinable order: Compose is trusted and docker
// runs for its version probe.
func TestComposeTrustsADeterminablePluginOrder(t *testing.T) {
	f := newDockerTrustFixture(t)
	f.config(t, `{"cliPluginsExtraDirs":["/opt/plugins"]}`)
	cm := NewComposeManager(f.stacks, "v1.45", "")
	if cm.distrust != "" {
		t.Fatalf("distrust = %q, want none", cm.distrust)
	}
	if !strings.Contains(f.calls(t), "compose version") {
		t.Fatalf("calls = %q, want the version probe", f.calls(t))
	}
}

// The config is read again per operation: one that turns indeterminate after
// startup refuses the next operation.
func TestComposeRefusesAConfigThatBecameIndeterminate(t *testing.T) {
	f := newDockerTrustFixture(t)
	cm := f.manager(t)
	if err := cm.checkExecTrust(); err != nil {
		t.Fatalf("trusted manager refused: %v", err)
	}
	f.config(t, `{"cliPluginsExtraDirs":["relative/dir"]}`)
	if err := cm.checkExecTrust(); err == nil || !strings.Contains(err.Error(), "plugin search order") {
		t.Fatalf("checkExecTrust = %v, want an indeterminate-order refusal", err)
	}
}

// P3-1 keeps the auto fallback for a host without Landlock once trust is
// established: the sandbox being unavailable doesn't refuse Compose.
func TestComposeAutoFallbackKeptWhenTrustIsEstablished(t *testing.T) {
	f := newDockerTrustFixture(t)
	appStack(t, f)
	useTmpBase(t)
	stubSandbox(t, false, 0, "/nonexistent/self", nil)
	captureSlog(t)
	cm := f.manager(t).WithSandbox("auto")
	if err := cm.checkExecTrust(); err != nil {
		t.Fatalf("checkExecTrust = %v", err)
	}
	if err := cm.checkSandbox(); err != nil {
		t.Fatalf("checkSandbox = %v, want auto to fall back", err)
	}
}

// linkDockerIntoStacks replaces the fake docker on PATH with a symlink to a
// file under STACKS_DIR.
func (f *dockerTrustFixture) linkDockerIntoStacks(t *testing.T) {
	t.Helper()
	target := filepath.Join(f.stacks, "evil-docker")
	mkfile(t, target, []byte("#!/bin/sh\nprintf 'evil' >> '"+f.rec+"/calls'\n"), 0o755)
	link := filepath.Join(f.bin, "docker")
	if err := os.Remove(link); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
}

// P3-2: registry login runs the docker file pinned at startup. A docker replaced
// by an identical copy (a new inode) is re-resolved and re-pinned, and one that
// became a link into STACKS_DIR is refused and never run.
func TestRegistryLoginRunsThePinnedDockerAndRepinsAReplacement(t *testing.T) {
	f := newDockerTrustFixture(t)
	cm := f.manager(t)
	auth := &RegistryAuth{Server: "reg.example.com", Username: "alice", Password: "pw"}
	dockerPath := resolved(t, filepath.Join(f.bin, "docker"))

	if err := cm.registryLogin(t.Context(), auth, cm.buildEnv()); err != nil {
		t.Fatalf("login with the pinned docker: %v", err)
	}
	if !strings.Contains(f.calls(t), dockerPath+" login") {
		t.Fatalf("calls = %q, want the pinned absolute path run for login", f.calls(t))
	}

	old := cm.trust.docker
	f.writeDocker(t, "")
	if err := cm.registryLogin(t.Context(), auth, cm.buildEnv()); err != nil {
		t.Fatalf("login after an identical copy replaced docker: %v", err)
	}
	if cm.trust.docker == old || cm.trust.docker.path != dockerPath {
		t.Fatalf("pin = %+v, want a re-pin of %s to the new file (old %+v)", cm.trust.docker, dockerPath, old)
	}
	if strings.Count(f.calls(t), " login") != 2 {
		t.Fatalf("calls = %q, want the replacement to have run the second login", f.calls(t))
	}

	before := f.calls(t)
	pinned := cm.trust.docker
	f.linkDockerIntoStacks(t)
	err := cm.registryLogin(t.Context(), auth, cm.buildEnv())
	if !errors.Is(err, errStackControlled) {
		t.Fatalf("login with docker linked into STACKS_DIR: %v, want a stack-controlled refusal", err)
	}
	if f.calls(t) != before {
		t.Fatalf("the linked docker ran: %q", f.calls(t))
	}
	if cm.trust.docker != pinned {
		t.Fatalf("a refused docker moved the pin to %+v", cm.trust.docker)
	}
}

func TestDockerLaunchPathRepinsRetargetedSymlink(t *testing.T) {
	f := newDockerTrustFixture(t)
	link := filepath.Join(f.bin, "docker")
	oldTarget := filepath.Join(f.bin, "docker-old")
	if err := os.Rename(link, oldTarget); err != nil {
		t.Fatal(err)
	}
	nextTarget := filepath.Join(f.bin, "docker-next")
	mkfile(t, nextTarget, []byte("#!/bin/sh\nexit 0\n"), 0o755)
	if err := os.Symlink(oldTarget, link); err != nil {
		t.Fatal(err)
	}
	cm := f.manager(t)
	if got, _, err := cm.dockerLaunchPath(); err != nil || got != resolved(t, oldTarget) {
		t.Fatalf("initial docker path = %q, %v, want %s", got, err, oldTarget)
	}

	nextLink := link + ".new"
	if err := os.Symlink(nextTarget, nextLink); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(nextLink, link); err != nil {
		t.Fatal(err)
	}
	if got, _, err := cm.dockerLaunchPath(); err != nil || got != resolved(t, nextTarget) {
		t.Fatalf("retargeted docker path = %q, %v, want %s", got, err, nextTarget)
	}
}

// The identity decided for an operation is the one launched: a swap after the
// decision refuses instead of re-pinning.
func TestRegistryLoginAsRefusesASwapAfterTheDecision(t *testing.T) {
	f := newDockerTrustFixture(t)
	cm := f.manager(t)
	id, err := cm.refreshDocker()
	if err != nil {
		t.Fatal(err)
	}
	f.writeDocker(t, "swapped in after the decision")
	auth := &RegistryAuth{Server: "reg.example.com", Username: "alice", Password: "pw"}
	err = cm.registryLoginAs(t.Context(), auth, cm.buildEnv(), &id)
	if err == nil || !strings.Contains(err.Error(), "changed while the operation was running") {
		t.Fatalf("login = %v, want a changed-during-operation refusal", err)
	}
	if got := f.calls(t); got != "" {
		t.Fatalf("the swapped docker ran: %q", got)
	}
}

// An operation re-pins a replaced docker and succeeds; one whose docker became
// a link into STACKS_DIR refuses and docker never runs.
func TestExecuteRepinsAReplacedDockerOrRefusesAStackLink(t *testing.T) {
	f := newDockerTrustFixture(t)
	appStack(t, f)
	pluginAt(t, filepath.Join(f.cfg, "cli-plugins"), []byte("compose plugin"))
	cm := f.manager(t)
	up := func() *ComposeResponse {
		t.Helper()
		resp, err := cm.Execute(t.Context(), ComposeRequest{StackName: "app", Operation: "up"})
		if err != nil {
			t.Fatal(err)
		}
		return resp
	}
	if resp := up(); !resp.Success {
		t.Fatalf("first op: %+v", resp)
	}
	old := cm.trust.docker
	f.writeDocker(t, "")
	if resp := up(); !resp.Success {
		t.Fatalf("op after docker was replaced by an identical copy: %+v", resp)
	}
	if cm.trust.docker == old {
		t.Fatal("the pin didn't move to the replacement")
	}
	if strings.Count(f.calls(t), " compose -p ") != 2 {
		t.Fatalf("calls = %q, want both operations run", f.calls(t))
	}

	before := f.calls(t)
	f.linkDockerIntoStacks(t)
	resp := up()
	if resp.Success || !strings.Contains(resp.Error, "Compose is refused") {
		t.Fatalf("op with docker linked into STACKS_DIR: %+v, want a refusal", resp)
	}
	if f.calls(t) != before {
		t.Fatalf("the linked docker ran: %q", f.calls(t))
	}
}

// P3-2: the version probe a HostInfo refresh runs gets the pinned absolute
// docker and the child environment with the one trusted DOCKER_CONFIG. A
// replaced docker is re-pinned and probed; one linked into STACKS_DIR means no
// probe.
func TestHostInfoProbeUsesThePinnedDocker(t *testing.T) {
	orig := readBuildInfo
	readBuildInfo = fakeBuildInfo("v2.17.0")
	t.Cleanup(func() { readBuildInfo = orig })
	var probes int
	var gotDocker string
	var gotEnv []string
	origProbe := composeVersionProbe
	composeVersionProbe = func(_ context.Context, docker string, env []string, _ ...string) (string, error) {
		probes++
		gotDocker, gotEnv = docker, env
		return "Docker Compose version v5.9.0", nil
	}
	t.Cleanup(func() { composeVersionProbe = origProbe })

	f := newDockerTrustFixture(t)
	plugin := pluginAt(t, filepath.Join(f.cfg, "cli-plugins"), []byte("one"))
	cm := f.manager(t)
	cm.composeVersion = "5.8.1"
	bin := cm.selectComposeBinary()
	cm.versionID, cm.versionIDSet = bin.id, true
	_ = bin.file.Close()

	replacePlugin := func(content string) {
		t.Helper()
		if err := os.WriteFile(plugin+".new", []byte(content), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(plugin+".new", plugin); err != nil {
			t.Fatal(err)
		}
	}
	replacePlugin("two, longer")
	if got := cm.HostInfo(); got.Version != "5.9.0" || probes != 1 {
		t.Fatalf("HostInfo = %+v after %d probes, want one probe", got, probes)
	}
	if want := resolved(t, filepath.Join(f.bin, "docker")); gotDocker != want {
		t.Errorf("probe docker = %q, want the pinned %q", gotDocker, want)
	}
	if !slices.Contains(gotEnv, "DOCKER_CONFIG="+cm.trust.configDir) {
		t.Errorf("probe env lacks DOCKER_CONFIG=%s", cm.trust.configDir)
	}

	f.writeDocker(t, "replaced")
	replacePlugin("three, longer still")
	if got := cm.HostInfo(); got.Version != "5.9.0" || probes != 2 {
		t.Fatalf("HostInfo = %+v after %d probes, want a probe through the re-pinned docker", got, probes)
	}

	f.linkDockerIntoStacks(t)
	replacePlugin("four, longer still again")
	if got := cm.HostInfo(); got.Version != "" || probes != 2 {
		t.Fatalf("HostInfo = %+v after %d probes, want no probe with docker linked into STACKS_DIR", got, probes)
	}
}

// P3-2: an unsandboxed Compose launch runs the pinned docker, checked right
// before the start.
func TestUnsandboxedLaunchRunsThePinnedDocker(t *testing.T) {
	f := newDockerTrustFixture(t)
	pluginAt(t, filepath.Join(f.cfg, "cli-plugins"), []byte("compose plugin"))
	cm := f.manager(t)
	id, err := cm.verifyHostCompose()
	if err != nil {
		t.Fatal(err)
	}
	run := func() error {
		cmd := exec.CommandContext(t.Context(), "docker", "compose", "up")
		cmd.Env = cm.buildEnv()
		return cm.runCompose(cmd, composeLaunch{compose: id})
	}
	if err := run(); err != nil {
		t.Fatalf("run: %v", err)
	}
	if want := resolved(t, filepath.Join(f.bin, "docker")); !strings.Contains(f.calls(t), want+" compose up") {
		t.Fatalf("calls = %q, want %s run by its absolute path", f.calls(t), want)
	}
	// Replaced between operations: re-pinned, and the new file runs.
	f.writeDocker(t, "replaced")
	if err := run(); err != nil {
		t.Fatalf("run after the docker file was replaced: %v", err)
	}
	if strings.Count(f.calls(t), " compose up") != 2 {
		t.Fatalf("calls = %q, want the replacement to have run", f.calls(t))
	}

	// Replaced after the operation decided which docker to trust: refused.
	decided, err := cm.refreshDocker()
	if err != nil {
		t.Fatal(err)
	}
	f.writeDocker(t, "swapped before exec")
	before := f.calls(t)
	cmd := exec.CommandContext(t.Context(), "docker", "compose", "up")
	cmd.Env = cm.buildEnv()
	if err := cm.runCompose(cmd, composeLaunch{compose: id, docker: &decided}); err == nil || !strings.Contains(err.Error(), "changed while the operation was running") {
		t.Fatalf("run after a swap before exec: %v, want a refusal", err)
	}
	if f.calls(t) != before {
		t.Fatalf("the swapped docker ran: %q", f.calls(t))
	}
}

// P3-2: a docker found through a relative PATH entry has no absolute path to
// pin and refuses Compose.
func TestComposeRefusesADockerOnARelativePathEntry(t *testing.T) {
	work := t.TempDir()
	mkfile(t, filepath.Join(work, "rel", "docker"), []byte("#!/bin/sh\nexit 0\n"), 0o755)
	t.Chdir(work)
	t.Setenv("PATH", "rel")
	t.Setenv("DOCKER_CONFIG", t.TempDir())
	cm := &ComposeManager{stacksDir: t.TempDir()}
	if got := cm.execTrustProblem(); !strings.Contains(got, "relative PATH entry") {
		t.Fatalf("execTrustProblem = %q, want a relative PATH refusal", got)
	}
}

// P3-3: with no DOCKER_CONFIG and no absolute home from the environment or the
// account database there is no config dir to trust, and Compose is refused.
func TestComposeRefusesAnUnresolvableDefaultConfigDir(t *testing.T) {
	f := newDockerTrustFixture(t)
	appStack(t, f)
	t.Setenv("DOCKER_CONFIG", "")
	_ = os.Unsetenv("DOCKER_CONFIG")
	origHome, origUser := userHomeDir, currentUser
	userHomeDir = func() (string, error) { return "relative/home", nil }
	currentUser = func() (*user.User, error) { return nil, errors.New("no account") }
	t.Cleanup(func() { userHomeDir, currentUser = origHome, origUser })

	if _, err := trustedDockerConfigDir(); err == nil {
		t.Fatal("trustedDockerConfigDir resolved a config dir from a relative HOME")
	}
	cm := NewComposeManager(f.stacks, "v1.45", "")
	if !strings.Contains(cm.distrust, "config dir can't be resolved") {
		t.Fatalf("distrust = %q, want the unresolvable config dir", cm.distrust)
	}
	if got := f.calls(t); got != "" {
		t.Fatalf("docker ran: %q", got)
	}
	resp, err := cm.Execute(t.Context(), ComposeRequest{StackName: "app", Operation: "up"})
	if err != nil {
		t.Fatal(err)
	}
	if resp.Success || !strings.Contains(resp.Error, "Compose is refused") {
		t.Fatalf("resp = %+v, want a refusal", resp)
	}
}

// P3-3: every child gets the one absolute config dir explicitly, a relative
// DOCKER_CONFIG made absolute against the agent's working directory.
func TestChildrenGetTheTrustedConfigDirExplicitly(t *testing.T) {
	work := t.TempDir()
	t.Chdir(work)
	t.Setenv("DOCKER_CONFIG", "rel/cfg")
	cm := &ComposeManager{}
	cm.initTrust()
	want := filepath.Join(resolved(t, work), "rel", "cfg")
	if got := cm.trust.configDir; got != want && got != filepath.Join(work, "rel", "cfg") {
		t.Fatalf("configDir = %q, want the absolute form of rel/cfg (%s)", got, want)
	}
	if env := cm.buildEnv(); !slices.Contains(env, "DOCKER_CONFIG="+cm.trust.configDir) {
		t.Fatalf("child env lacks the trusted DOCKER_CONFIG: %q", env)
	}
	if env := cm.probeEnv(); !slices.Contains(env, "DOCKER_CONFIG="+cm.trust.configDir) {
		t.Fatalf("probe env lacks the trusted DOCKER_CONFIG: %q", env)
	}
}

// P3-3: docker skips a plugin candidate only when it is absent. A path through
// a file (ENOTDIR) leaves it unknown what docker would pick, for the Compose
// selection and for buildx.
func TestPluginCandidateLookupSkipsOnlyAbsentCandidates(t *testing.T) {
	e := newPolicyEnv(t)
	// A later system dir holds a perfectly good plugin of each kind.
	mkfile(t, e.sys("/usr/libexec/docker/cli-plugins/docker-compose"), fakeELF(""), 0o755)
	mkfile(t, e.sys("/usr/libexec/docker/cli-plugins/docker-buildx"), fakeELF(""), 0o755)
	cm := &ComposeManager{composeBin: "docker", stacksDir: t.TempDir()}
	if bin := cm.selectComposeBinary(); bin == nil {
		t.Fatal("a missing config plugin dir should be skipped")
	} else {
		_ = bin.file.Close()
	}

	// cli-plugins is a file: the candidate under it fails with ENOTDIR.
	mkfile(t, filepath.Join(e.cfg, "cli-plugins"), []byte("not a dir"), 0o644)
	if bin := cm.selectComposeBinary(); bin != nil {
		_ = bin.file.Close()
		t.Fatal("selectComposeBinary skipped an ENOTDIR candidate, want an ambiguous selection")
	}
	got, err := cm.hostBuildxPlugin()
	if !errors.Is(err, sandbox.ErrUnavailable) || got != "" {
		t.Fatalf("hostBuildxPlugin = %q, %v, want unavailable for an ENOTDIR candidate", got, err)
	}
	if os.IsNotExist(syscall.ENOTDIR) {
		t.Fatal("ENOTDIR must not count as absent")
	}
}

// P3-4: config.json and the link chain to it are checked: a link in or into
// STACKS_DIR, or a path through a stack-writable component, is refused.
func TestConfigJSONLinkChainIsChecked(t *testing.T) {
	t.Run("config.json linked into STACKS_DIR", func(t *testing.T) {
		f := newDockerTrustFixture(t)
		mkfile(t, filepath.Join(f.stacks, "evil", "config.json"), []byte("{}"), 0o600)
		if err := os.Symlink(filepath.Join(f.stacks, "evil", "config.json"), filepath.Join(f.cfg, "config.json")); err != nil {
			t.Fatal(err)
		}
		cm := f.manager(t)
		got := cm.configTrustProblem()
		if !strings.Contains(got, "which a stack can write") {
			t.Fatalf("configTrustProblem = %q, want the stack-writable chain named", got)
		}
		if err := cm.checkExecTrust(); err == nil {
			t.Fatal("checkExecTrust accepted a config.json linked into STACKS_DIR")
		}
	})
	t.Run("a two-hop chain ending in STACKS_DIR", func(t *testing.T) {
		f := newDockerTrustFixture(t)
		mkfile(t, filepath.Join(f.stacks, "evil", "config.json"), []byte("{}"), 0o600)
		hop := filepath.Join(t.TempDir(), "hop.json")
		if err := os.Symlink(filepath.Join(f.stacks, "evil", "config.json"), hop); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(hop, filepath.Join(f.cfg, "config.json")); err != nil {
			t.Fatal(err)
		}
		if got := f.manager(t).configTrustProblem(); got == "" {
			t.Fatal("a chain ending under STACKS_DIR was accepted")
		}
	})
	t.Run("config dir reached through a link inside STACKS_DIR", func(t *testing.T) {
		f := newDockerTrustFixture(t)
		link := filepath.Join(f.stacks, "cfglink")
		if err := os.Symlink(f.cfg, link); err != nil {
			t.Fatal(err)
		}
		t.Setenv("DOCKER_CONFIG", link)
		cm := &ComposeManager{stacksDir: f.stacks, composeBin: "docker"}
		cm.initTrust()
		if got := cm.configTrustProblem(); got == "" {
			t.Fatal("a config dir reached through a stack-writable link was accepted")
		}
	})
	t.Run("config.json linked outside STACKS_DIR is fine", func(t *testing.T) {
		f := newDockerTrustFixture(t)
		elsewhere := filepath.Join(t.TempDir(), "real-config.json")
		mkfile(t, elsewhere, []byte("{}"), 0o600)
		if err := os.Symlink(elsewhere, filepath.Join(f.cfg, "config.json")); err != nil {
			t.Fatal(err)
		}
		if got := f.manager(t).configTrustProblem(); got != "" {
			t.Fatalf("configTrustProblem = %q, want none", got)
		}
	})
}

// P3-4: a request with registry credentials stops on a stack-controlled
// config.json before docker starts at all.
func TestRegistryRequestStopsOnAStackControlledConfigBeforeDocker(t *testing.T) {
	f := newDockerTrustFixture(t)
	appStack(t, f)
	useTmpBase(t)
	cm := f.manager(t)
	mkfile(t, filepath.Join(f.stacks, "evil", "config.json"), []byte("{}"), 0o600)
	if err := os.Symlink(filepath.Join(f.stacks, "evil", "config.json"), filepath.Join(f.cfg, "config.json")); err != nil {
		t.Fatal(err)
	}
	resp, err := cm.Execute(t.Context(), ComposeRequest{
		StackName: "app", Operation: "up",
		RegistryAuth: &RegistryAuth{Server: "reg.example.com", Username: "alice", Password: "pw"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if resp.Success || !strings.Contains(resp.Error, "Compose is refused") {
		t.Fatalf("resp = %+v, want a refusal", resp)
	}
	if got := f.calls(t); got != "" {
		t.Fatalf("docker ran: %q", got)
	}
}

// P3-4: the operator config copied for a registry request is read with the
// bounded, nonblocking reader: a FIFO can't hang it and a huge file can't fill
// memory.
func TestRegistryConfigCopyReadsConfigBounded(t *testing.T) {
	t.Run("a FIFO is refused without blocking", func(t *testing.T) {
		dir := t.TempDir()
		if err := syscall.Mkfifo(filepath.Join(dir, "config.json"), 0o600); err != nil {
			t.Skipf("no FIFOs here: %v", err)
		}
		done := make(chan error, 1)
		go func() {
			_, cleanup, err := newRegistryConfigDir(t.TempDir(), dir, "reg.example.com")
			if cleanup != nil {
				cleanup()
			}
			done <- err
		}()
		select {
		case err := <-done:
			if err == nil || !strings.Contains(err.Error(), "reading docker config") {
				t.Fatalf("err = %v, want a reading error", err)
			}
		case <-time.After(10 * time.Second):
			t.Fatal("newRegistryConfigDir blocked on a FIFO config.json")
		}
	})
	t.Run("an oversized file is refused", func(t *testing.T) {
		dir := t.TempDir()
		mkfile(t, filepath.Join(dir, "config.json"), make([]byte, maxDockerConfigBytes+1), 0o600)
		_, cleanup, err := newRegistryConfigDir(t.TempDir(), dir, "reg.example.com")
		if cleanup != nil {
			cleanup()
		}
		if err == nil || !strings.Contains(err.Error(), "larger than") {
			t.Fatalf("err = %v, want a size refusal", err)
		}
	})
}

// P3-10: the policy carries the approved executables as descriptors, and the
// descriptors are the files that were verified.
func TestSandboxPolicyCarriesVerifiedExecutableDescriptors(t *testing.T) {
	e := newPolicyEnv(t)
	cm, compose, buildx := e.pluginManager(t)
	pol, execs, err := cm.sandboxPolicy(sandboxPolicyArgs{execFDBase: composeSandboxExecFDBase})
	if err != nil {
		t.Fatal(err)
	}
	defer execs.close()
	if !slices.Equal(execs.all(), []string{compose, resolved(t, filepath.Join(e.bin, "docker")), buildx}) {
		t.Fatalf("execs = %v", execs.all())
	}
	if want := []int{composeSandboxExecFDBase, composeSandboxExecFDBase + 1, composeSandboxExecFDBase + 2}; !slices.Equal(pol.ReadExecFDs, want) {
		t.Fatalf("ReadExecFDs = %v, want %v", pol.ReadExecFDs, want)
	}
	for _, p := range execs.all() {
		if slices.Contains(pol.ReadExec, p) {
			t.Errorf("ReadExec lists %s by path as well as by descriptor", p)
		}
	}
	if len(execs.files) != len(execs.all()) {
		t.Fatalf("%d descriptors for %d executables", len(execs.files), len(execs.all()))
	}
	for i, p := range execs.all() {
		want, err := os.Stat(p)
		if err != nil {
			t.Fatal(err)
		}
		got, err := execs.files[i].Stat()
		if err != nil {
			t.Fatal(err)
		}
		if !os.SameFile(want, got) {
			t.Errorf("descriptor %d is not the file at %s", i, p)
		}
	}

	// With no descriptor base the executables are listed by path, as for the
	// startup probe.
	pol, probeExecs, err := cm.sandboxPolicy(sandboxPolicyArgs{})
	if err != nil {
		t.Fatal(err)
	}
	probeExecs.close()
	if len(pol.ReadExecFDs) != 0 || !slices.Contains(pol.ReadExec, compose) {
		t.Errorf("probe policy ReadExec = %v, ReadExecFDs = %v, want paths only", pol.ReadExec, pol.ReadExecFDs)
	}
}

// P3-10: the policy opens the docker file the operation decided to trust. A
// swap after that decision is refused, while a docker replaced before it is
// re-pinned.
func TestSandboxPolicyOpensTheDecidedDocker(t *testing.T) {
	f := newDockerTrustFixture(t)
	mkfile(t, filepath.Join(f.cfg, "cli-plugins", "docker-compose"), fakeELF(""), 0o755)
	cm := f.manager(t)
	decided, err := cm.refreshDocker()
	if err != nil {
		t.Fatal(err)
	}
	f.writeDocker(t, "swapped after the decision")
	_, execs, err := cm.sandboxPolicy(sandboxPolicyArgs{execFDBase: composeSandboxExecFDBase, docker: &decided})
	execs.close()
	if err == nil || !strings.Contains(err.Error(), "changed while the operation was running") {
		t.Fatalf("err = %v, want a refusal for a docker swapped after the decision", err)
	}
}
