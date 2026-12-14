// SPDX-License-Identifier: MIT

package docker

import (
	"context"
	"debug/buildinfo"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime/debug"
	"strings"
	"syscall"
	"time"
)

// ComposeHost reports the Compose the agent runs on the host: the Compose
// version from its own version output, and the compose-go version read from the
// binary's Go build info. ComposeGo is empty when it couldn't be read (a non-Go
// or stripped binary, or an unresolvable path).
type ComposeHost struct {
	Version   string `json:"version,omitempty"`
	ComposeGo string `json:"composeGo,omitempty"`
	// Sandbox is the COMPOSE_SANDBOX state; nil when it was never configured.
	Sandbox *ComposeSandboxInfo `json:"sandbox,omitempty"`
}

// Values of COMPOSE_VERSION_CHECK.
const (
	ComposeVersionCheckWarn    = "warn"
	ComposeVersionCheckRequire = "require"
)

// composeGoModule is the module whose version in the host Compose binary's
// build info decides which parser the host runs.
const composeGoModule = "github.com/compose-spec/compose-go/v2"

// testedComposeGoMajor and testedComposeGoMinor are the one compose-go series
// the input guard's parity tests cover (v2.17.x, bundled with Compose v5.8.x).
// Widen the range only together with a parity test for the new minor: hosts on
// an older compose-go have parsed ~name and similar differently.
const (
	testedComposeGoMajor = "2"
	testedComposeGoMinor = "17"
)

// testedComposeGoRange is the human-readable form of the tested range.
const testedComposeGoRange = "v" + testedComposeGoMajor + "." + testedComposeGoMinor + ".x"

// maxComposeBinaryBytes caps the size of a Compose binary the version check
// will inspect. Compose is a few tens of MiB; anything past this is not it.
const maxComposeBinaryBytes = 512 << 20

// maxDockerConfigBytes caps the Docker config.json the agent reads. A real one
// is a few KiB of registry credential state.
const maxDockerConfigBytes = 1 << 20

// composeVersionProbeTimeout bounds the version probe that re-reads the Compose
// version after the executable was replaced.
const composeVersionProbeTimeout = 10 * time.Second

// composeVersionProbe runs `docker compose version` with the docker executable
// at docker ("" runs "docker" from PATH) and the environment env, and returns
// its output. A variable so tests can stub it.
var composeVersionProbe = func(ctx context.Context, docker string, env []string) (string, error) {
	if docker == "" {
		docker = "docker"
	}
	cmd := exec.CommandContext(ctx, docker, "compose", "version") // #nosec G204 -- the docker CLI pinned at startup, verified before this launch.
	cmd.Env = env
	out, err := cmd.CombinedOutput()
	return string(out), err
}

// readBuildInfo reads a binary's embedded Go build info without running it,
// from the descriptor the caller already verified. A variable so tests can
// return a fake *debug.BuildInfo.
var readBuildInfo = func(r io.ReaderAt) (*debug.BuildInfo, error) {
	return buildinfo.Read(r)
}

// composeGoInRange reports whether v is in the tested compose-go series.
func composeGoInRange(v string) bool {
	parts := strings.Split(strings.TrimPrefix(v, "v"), ".")
	return len(parts) >= 3 && parts[0] == testedComposeGoMajor && parts[1] == testedComposeGoMinor
}

// composeVersionFullRe pulls the full version out of `docker compose version`
// or `docker-compose version` output. It is case-sensitive on purpose: under
// (?i) Go folds U+017F and U+212A into s and k, so non-ASCII runes would match
// the [A-Za-z] suffix class.
var composeVersionFullRe = regexp.MustCompile(`\b[vV]?(\d+\.\d+\.\d+[0-9A-Za-z.+_-]*)`)

func parseComposeVersion(out string) string {
	if m := composeVersionFullRe.FindStringSubmatch(out); m != nil {
		return m[1]
	}
	return ""
}

// systemRoot prefixes the system paths the host Compose resolution and the
// sandbox policy read (/usr/libexec/..., /etc/ssl, ...). Empty in production;
// tests point it at a fake root.
var systemRoot = ""

// onSystemRoot returns p under systemRoot.
func onSystemRoot(p string) string {
	if systemRoot == "" {
		return p
	}
	return filepath.Join(systemRoot, p)
}

// composeSystemPluginDirs are the plugin dirs the docker CLI searches after
// the user's own, in its order.
var composeSystemPluginDirs = []string{
	"/usr/local/lib/docker/cli-plugins",
	"/usr/local/libexec/docker/cli-plugins",
	"/usr/lib/docker/cli-plugins",
	"/usr/libexec/docker/cli-plugins",
}

// composePluginDirs lists the dirs where the docker CLI looks for CLI plugins,
// in its search order: the cliPluginsExtraDirs the config.json in configDir
// names (configDir, or DOCKER_CONFIG, else ~/.docker, when empty), then
// configDir/cli-plugins, then the system plugin dirs. ok is false when the
// order can't be known: the config exists but can't be read or parsed, or an
// extra dir is relative (the CLI would resolve it against its working
// directory). Callers treat that as unknown rather than guess.
func composePluginDirs(configDir string) (dirs []string, ok bool) {
	dirs, err := composePluginDirsFor(configDir)
	return dirs, err == nil
}

// composePluginDirsFor is composePluginDirs with the reason the order is
// unknown, an error wrapping errPluginOrderUnknown.
func composePluginDirsFor(configDir string) ([]string, error) {
	var dirs []string
	if configDir == "" {
		configDir = operatorDockerConfigDir()
	}
	if configDir != "" {
		extras, err := cliPluginsExtraDirs(configDir)
		if err != nil {
			return nil, fmt.Errorf("%w: %s can't be read: %w", errPluginOrderUnknown, filepath.Join(configDir, "config.json"), err)
		}
		for _, d := range extras {
			if !filepath.IsAbs(d) {
				return nil, fmt.Errorf("%w: cliPluginsExtraDirs entry %q is relative", errPluginOrderUnknown, d)
			}
			dirs = append(dirs, d)
		}
		dirs = append(dirs, filepath.Join(configDir, "cli-plugins"))
	}
	for _, d := range composeSystemPluginDirs {
		dirs = append(dirs, onSystemRoot(d))
	}
	return dirs, nil
}

// openRegularFile opens path for reading without blocking and checks the
// descriptor: it must be a regular file no larger than maxSize.
func openRegularFile(path string, maxSize int64) (*os.File, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0) // #nosec G304 -- resolved policy input path.
	if err != nil {
		return nil, err
	}
	st, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, err
	}
	if !st.Mode().IsRegular() {
		_ = f.Close()
		return nil, fmt.Errorf("%s is not a regular file", path)
	}
	if st.Size() > maxSize {
		_ = f.Close()
		return nil, fmt.Errorf("%s is larger than %d bytes", path, maxSize)
	}
	return f, nil
}

// readDockerConfigFile reads dir/config.json through a nonblocking descriptor
// it has checked: a regular file of at most maxDockerConfigBytes. A FIFO at the
// path can't hang the read and a huge file can't exhaust memory. A missing file
// returns an error that satisfies errors.Is(err, os.ErrNotExist).
func readDockerConfigFile(dir string) ([]byte, error) {
	f, err := openRegularFile(filepath.Join(dir, "config.json"), maxDockerConfigBytes)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	raw, err := io.ReadAll(io.LimitReader(f, maxDockerConfigBytes+1))
	if err != nil {
		return nil, err
	}
	if len(raw) > maxDockerConfigBytes {
		return nil, fmt.Errorf("%s is larger than %d bytes", filepath.Join(dir, "config.json"), maxDockerConfigBytes)
	}
	return raw, nil
}

// cliPluginsExtraDirs reads cliPluginsExtraDirs from configDir/config.json. A
// missing config has none.
func cliPluginsExtraDirs(configDir string) ([]string, error) {
	raw, err := readDockerConfigFile(configDir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	var cfg struct {
		Extra []string `json:"cliPluginsExtraDirs"`
	}
	if err := json.Unmarshal(raw, &cfg); err != nil {
		return nil, err
	}
	return cfg.Extra, nil
}

// composePluginPaths lists where the docker CLI looks for the compose plugin,
// in its search order, for the Docker config dir configDir ("" for the
// environment's). It is empty when the order is unknown.
func composePluginPaths(configDir string) []string {
	dirs, ok := composePluginDirs(configDir)
	if !ok {
		return nil
	}
	paths := make([]string, 0, len(dirs))
	for _, d := range dirs {
		paths = append(paths, filepath.Join(d, "docker-compose"))
	}
	return paths
}

// composeBinaryID is the identity of the file a Compose check ran against. A
// changed identity means the executable was replaced and the check is stale.
type composeBinaryID struct {
	path  string
	dev   uint64
	ino   uint64
	size  int64
	mtime int64 // UnixNano
}

// composeBinary is an opened, verified Compose executable.
type composeBinary struct {
	id   composeBinaryID
	file *os.File
}

// openComposeBinary opens the file at path without blocking and checks the
// descriptor, not the path: it must be a regular, executable file no larger
// than maxComposeBinaryBytes. A FIFO or device at a candidate path can't hang
// the open or the read, and what is inspected is what was opened. A path that
// doesn't exist returns os.ErrNotExist.
func openComposeBinary(path string) (*composeBinary, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0) // #nosec G304 -- resolved Compose candidate path.
	if err != nil {
		return nil, err
	}
	st, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, err
	}
	switch {
	case !st.Mode().IsRegular():
		_ = f.Close()
		return nil, fmt.Errorf("%s is not a regular file", path)
	case st.Mode().Perm()&0o111 == 0:
		_ = f.Close()
		return nil, fmt.Errorf("%s is not executable", path)
	case st.Size() > maxComposeBinaryBytes:
		_ = f.Close()
		return nil, fmt.Errorf("%s is larger than %d bytes", path, int64(maxComposeBinaryBytes))
	}
	id := composeBinaryID{path: path, size: st.Size(), mtime: st.ModTime().UnixNano()}
	if sys, ok := st.Sys().(*syscall.Stat_t); ok {
		id.dev, id.ino = uint64(sys.Dev), uint64(sys.Ino) // #nosec G115 -- identity only; widths differ by platform.
	}
	return &composeBinary{id: id, file: f}, nil
}

// selectComposeBinary opens the Compose binary this manager runs: in plugin
// mode the first docker-compose docker's own search finds, honoring the
// effective config's cliPluginsExtraDirs, and in standalone mode the binary on
// PATH. A candidate that exists but isn't a usable regular executable, or a
// search order that can't be determined, makes the selection ambiguous and
// returns nil: docker would run something we can't vouch for. The caller
// closes the result.
func (cm *ComposeManager) selectComposeBinary() *composeBinary {
	var candidates []string
	if cm.composeBin == "docker" {
		candidates = composePluginPaths(cm.dockerConfigDir())
	} else if p, err := exec.LookPath(cm.composeBin); err == nil {
		candidates = []string{p}
	}
	for _, c := range candidates {
		resolved, err := filepath.EvalSymlinks(c)
		if err != nil {
			// Not there (or a dangling link): docker moves to the next dir, and
			// only for that error. Any other failure (a link loop, a denied
			// directory, a path through a file) leaves it unknown what docker
			// would pick, so the selection is ambiguous.
			if os.IsNotExist(err) {
				continue
			}
			return nil
		}
		bin, err := openComposeBinary(resolved)
		if err != nil {
			if os.IsNotExist(err) {
				continue
			}
			return nil
		}
		return bin
	}
	return nil
}

// hostComposeBinary returns the resolved path of the Compose binary this
// manager runs, or "" when it can't be found or the selection is ambiguous.
func (cm *ComposeManager) hostComposeBinary() string {
	bin := cm.selectComposeBinary()
	if bin == nil {
		return ""
	}
	defer func() { _ = bin.file.Close() }()
	return bin.id.path
}

// composeGoVersion returns the effective compose-go version in bi, or "" when
// it can't be vouched for: the module is absent, or it is replaced by another
// module path, a local directory or an unversioned module. A replacement of the
// same module at another version is the version the binary runs.
func composeGoVersion(bi *debug.BuildInfo) string {
	for _, dep := range bi.Deps {
		if dep.Path != composeGoModule {
			continue
		}
		if r := dep.Replace; r != nil {
			if r.Path != composeGoModule || r.Version == "" {
				return ""
			}
			return r.Version
		}
		return dep.Version
	}
	return ""
}

// HostInfo returns the host Compose and compose-go versions and the Compose
// sandbox state. The versions are read from the selected binary and cached by
// its file identity (path, device, inode, size, mtime), so an upgrade that
// replaces the executable is picked up on the next call instead of staying
// approved for the life of the agent.
func (cm *ComposeManager) HostInfo() ComposeHost {
	cm.hostMu.Lock()
	host := cm.currentHostLocked()
	cm.hostMu.Unlock()
	if info, ok := cm.SandboxInfo(); ok {
		host.Sandbox = &info
	}
	return host
}

// currentHostLocked selects the Compose binary and returns its host info. See
// hostForLocked. cm.hostMu is held.
func (cm *ComposeManager) currentHostLocked() ComposeHost {
	bin := cm.selectComposeBinary()
	if bin != nil {
		defer func() { _ = bin.file.Close() }()
	}
	return cm.hostForLocked(bin)
}

// hostForLocked returns the cached host info when bin is the binary it was read
// from, and re-reads the build info from bin's descriptor otherwise. Nothing
// from the stack is executed. An empty compose-go means unknown: a non-Go or
// stripped binary, an ambiguous or unresolvable selection (bin is nil), or a
// replaced compose-go module.
//
// The Compose version comes from running `docker compose version` once at
// startup, so a replaced executable would otherwise pair the new compose-go
// with the old version. When the identity differs from the one the version was
// read for, the version is read again (and cleared when that fails). cm.hostMu
// is held.
func (cm *ComposeManager) hostForLocked(bin *composeBinary) ComposeHost {
	var id composeBinaryID
	if bin != nil {
		id = bin.id
	}
	if cm.hostSet && cm.hostSeen == id {
		return cm.host
	}
	if cm.versionIDSet && cm.versionID != id {
		cm.composeVersion = ""
		if bin != nil && cm.distrust == "" {
			// The probe runs the docker file pinned at startup, checked right
			// before the launch, in the child environment with the one trusted
			// DOCKER_CONFIG. A replaced docker leaves the version unknown.
			if docker, _, err := cm.dockerLaunchPath(); err == nil {
				ctx, cancel := context.WithTimeout(context.Background(), composeVersionProbeTimeout)
				if out, err := composeVersionProbe(ctx, docker, cm.probeEnv()); err == nil {
					cm.composeVersion = parseComposeVersion(out)
				}
				cancel()
			}
		}
		cm.versionID = id
	}
	host := ComposeHost{Version: cm.composeVersion}
	if bin != nil {
		if bi, err := readBuildInfo(bin.file); err == nil && bi != nil {
			host.ComposeGo = composeGoVersion(bi)
		}
	}
	cm.host, cm.hostSeen, cm.hostSet = host, id, true
	return host
}

// verifyHostCompose selects the Compose binary once, applies
// COMPOSE_VERSION_CHECK to that binary and returns its identity. The caller
// keeps the identity and the launch checks it again (verifyComposeIdentity, and
// the sandbox policy), so the version that was approved is the Compose that
// runs. A nil selection returns the zero identity.
func (cm *ComposeManager) verifyHostCompose() (composeBinaryID, error) {
	cm.hostMu.Lock()
	defer cm.hostMu.Unlock()
	bin := cm.selectComposeBinary()
	var id composeBinaryID
	if bin != nil {
		defer func() { _ = bin.file.Close() }()
		id = bin.id
	}
	return id, cm.versionRefusal(cm.hostForLocked(bin).ComposeGo)
}

// verifyComposeIdentity refuses when the Compose executable is no longer the
// file verifyHostCompose approved: an upgrade or a swap between the version
// decision and the launch.
func (cm *ComposeManager) verifyComposeIdentity(want composeBinaryID) error {
	bin := cm.selectComposeBinary()
	var got composeBinaryID
	if bin != nil {
		got = bin.id
		_ = bin.file.Close()
	}
	if got != want {
		return refuse("the Compose executable changed while the operation was waiting; retry it")
	}
	return nil
}

// WithVersionCheck sets COMPOSE_VERSION_CHECK ("warn", the default, or
// "require") and logs one startup line with the host versions. It returns cm
// for chaining and logs at most once per manager.
func (cm *ComposeManager) WithVersionCheck(mode string) *ComposeManager {
	cm.versionCheck = mode
	cm.logOnce.Do(func() {
		host := cm.HostInfo()
		goVer := host.ComposeGo
		if goVer == "" {
			goVer = "unknown"
		}
		compose := host.Version
		if compose == "" {
			compose = "unknown"
		}
		attrs := []any{"compose", compose, "compose_go", goVer, "tested", testedComposeGoRange, "check", cm.checkMode()}
		if composeGoInRange(host.ComposeGo) {
			slog.Info("host compose version", attrs...)
		} else {
			slog.Warn("host compose-go version is outside the tested range", attrs...)
		}
	})
	return cm
}

func (cm *ComposeManager) checkMode() string {
	if cm.versionCheck == ComposeVersionCheckRequire {
		return ComposeVersionCheckRequire
	}
	return ComposeVersionCheckWarn
}

// checkHostVersion returns the refusal for a compose operation under
// COMPOSE_VERSION_CHECK=require when the host compose-go is outside the tested
// range or unknown. Under warn it never refuses.
func (cm *ComposeManager) checkHostVersion() error {
	_, err := cm.verifyHostCompose()
	return err
}

// versionRefusal applies COMPOSE_VERSION_CHECK to the compose-go version v.
func (cm *ComposeManager) versionRefusal(v string) error {
	if cm.checkMode() != ComposeVersionCheckRequire {
		return nil
	}
	if v == "" {
		return refuse(fmt.Sprintf("the host Compose's compose-go version is unknown and COMPOSE_VERSION_CHECK=require needs %s", testedComposeGoRange))
	}
	if !composeGoInRange(v) {
		return refuse(fmt.Sprintf("the host Compose's compose-go %s is outside the tested range %s and COMPOSE_VERSION_CHECK=require is set", v, testedComposeGoRange))
	}
	return nil
}

// underStacksDir reports whether path is inside the configured stacks dir.
func (cm *ComposeManager) underStacksDir(path string) bool {
	if cm.stacksDir == "" {
		return false
	}
	roots := []string{cm.stacksDir}
	if abs, err := filepath.Abs(cm.stacksDir); err == nil {
		roots = append(roots, abs)
	}
	if real, err := filepath.EvalSymlinks(cm.stacksDir); err == nil {
		roots = append(roots, real)
	}
	for _, root := range roots {
		if pathWithin(root, path) {
			return true
		}
	}
	return false
}

// stackControlled reports whether path, before or after following its links,
// lies inside STACKS_DIR. The request file API writes there, so anything that
// resolves into it can be replaced by a stack's own upload. A relative path is
// taken against the agent's working directory, as the launching code would.
func (cm *ComposeManager) stackControlled(path string) bool {
	if path == "" {
		return false
	}
	if abs, err := filepath.Abs(path); err == nil {
		path = abs
	}
	if cm.underStacksDir(path) {
		return true
	}
	if resolved, err := filepath.EvalSymlinks(path); err == nil && cm.underStacksDir(resolved) {
		return true
	}
	return false
}

// execTrustProblem checks, without running anything, that the executables and
// plugin locations Compose would use are outside STACKS_DIR: the docker and
// docker-compose files on PATH, the Docker config dir (and so its config.json
// and cli-plugins), every cliPluginsExtraDirs entry, and each docker-compose or
// docker-buildx plugin candidate those directories name. Each is checked as
// written and after its links are followed. It returns why one is
// stack-controlled, or why the plugin search order can't be determined (a
// relative cliPluginsExtraDirs entry, a config.json that can't be read or
// parsed, a relative PATH entry for docker): an order nobody can vouch for is a
// refusal too. It returns "" when none is. It runs before the first subprocess
// so an executable a stack can replace never runs.
func (cm *ComposeManager) execTrustProblem() string {
	for _, name := range []string{"docker", "docker-compose"} {
		p, err := exec.LookPath(name)
		if err != nil {
			if errors.Is(err, exec.ErrDot) {
				return fmt.Sprintf("%s resolves through a relative PATH entry (%s)", name, p)
			}
			continue
		}
		if cm.stackControlled(p) {
			return fmt.Sprintf("%s resolves under STACKS_DIR (%s)", name, p)
		}
	}
	if reason := cm.configTrustProblem(); reason != "" {
		return reason
	}
	dirs, ok := composePluginDirs(cm.dockerConfigDir())
	if !ok {
		return "the Docker plugin search order can't be determined"
	}
	for _, d := range dirs {
		if cm.stackControlled(d) {
			return fmt.Sprintf("the Docker plugin dir %s is under STACKS_DIR", d)
		}
		for _, name := range []string{"docker-compose", "docker-buildx"} {
			if c := filepath.Join(d, name); cm.stackControlled(c) {
				return fmt.Sprintf("the Docker plugin %s resolves under STACKS_DIR", c)
			}
		}
	}
	return ""
}

// checkExecTrust returns the refusal for a compose operation when an
// executable Compose would run is stack-controlled. It applies in every sandbox
// mode: the sandbox can't make a file the stack wrote trustworthy. The Docker
// config (its dir, config.json and the plugin order it names) is checked again
// on every operation: it is read by the registry config and by every child.
func (cm *ComposeManager) checkExecTrust() error {
	if cm.distrust != "" {
		return refuse("Compose is refused: " + cm.distrust)
	}
	if cm.trust.init {
		if reason := cm.configTrustProblem(); reason != "" {
			return refuse("Compose is refused: " + reason)
		}
	}
	return nil
}
