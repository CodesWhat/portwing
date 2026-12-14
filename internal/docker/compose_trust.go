// SPDX-License-Identifier: MIT

package docker

import (
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"

	"github.com/codeswhat/portwing/internal/sandbox"
)

// maxTrustLinkHops bounds the links followed while checking a path's chain, the
// same limit the kernel applies.
const maxTrustLinkHops = 40

// dockerTrust is what the manager pins at startup about the Docker the agent
// runs outside the Compose sandbox: the docker CLI file (one absolute path and
// its identity) and the one absolute Docker config dir. A manager built
// without NewComposeManager (a test fixture) has init false and keeps the
// look-it-up-each-time behavior.
type dockerTrust struct {
	// mu guards docker and dockerErr, which a re-pin replaces.
	mu   sync.Mutex
	init bool
	// docker is the resolved docker CLI; dockerErr says why there is none.
	docker    composeBinaryID
	dockerErr error
	// configDir is the absolute Docker config dir, passed to every child as
	// DOCKER_CONFIG. Empty when it can't be resolved, which refuses Compose.
	configDir string
}

// trustedDockerConfigDir returns the absolute Docker config dir the CLI would
// use: DOCKER_CONFIG against the agent's working directory, else .docker under
// the agent's home. It is an error when neither can be determined (DOCKER_CONFIG
// unset and a relative or missing HOME with no account home), because then the
// config the agent inspects and the one a child reads could differ.
func trustedDockerConfigDir() (string, error) {
	if dir := os.Getenv("DOCKER_CONFIG"); dir != "" {
		abs, err := filepath.Abs(dir)
		if err != nil {
			return "", fmt.Errorf("DOCKER_CONFIG can't be made absolute: %w", err)
		}
		return abs, nil
	}
	home := accountHomeDir()
	if home == "" {
		return "", errors.New("the Docker config dir can't be resolved: DOCKER_CONFIG is unset and neither HOME nor the account database gives an absolute home directory")
	}
	return filepath.Join(home, ".docker"), nil
}

// dockerConfigDir is the Docker config dir the manager trusts: the one pinned
// at startup, or what the environment says for a manager that didn't pin one.
func (cm *ComposeManager) dockerConfigDir() string {
	if cm.trust.configDir != "" {
		return cm.trust.configDir
	}
	return operatorDockerConfigDir()
}

// initTrust pins the Docker config dir. An unresolvable one refuses Compose in
// every mode (cm.distrust). It runs before anything starts a process.
func (cm *ComposeManager) initTrust() {
	cm.trust.init = true
	dir, err := trustedDockerConfigDir()
	if err != nil {
		cm.distrust = err.Error()
		return
	}
	cm.trust.configDir = dir
}

// resolveDockerCLI finds the docker CLI on PATH and returns the path as found
// and the identity of the regular executable it resolves to, as an absolute path
// with its links followed. A PATH entry that is relative resolves against the
// agent's working directory, which isn't a location anyone vouched for, so it
// is an error.
func resolveDockerCLI() (written string, id composeBinaryID, err error) {
	p, err := exec.LookPath("docker")
	if err != nil {
		if errors.Is(err, exec.ErrDot) {
			return "", composeBinaryID{}, fmt.Errorf("docker resolves through a relative PATH entry (%s)", p)
		}
		return "", composeBinaryID{}, fmt.Errorf("the docker CLI can't be found: %w", err)
	}
	abs, err := filepath.Abs(p)
	if err != nil {
		return "", composeBinaryID{}, err
	}
	resolved, err := filepath.EvalSymlinks(abs)
	if err != nil {
		return "", composeBinaryID{}, fmt.Errorf("the docker CLI %s can't be resolved: %w", abs, err)
	}
	bin, err := openComposeBinary(resolved)
	if err != nil {
		return "", composeBinaryID{}, fmt.Errorf("the docker CLI %s: %w", resolved, err)
	}
	_ = bin.file.Close()
	return abs, bin.id, nil
}

// dockerPathProblem is the trust check a docker CLI must pass to be pinned: the
// path as found on PATH and the file it resolves to are outside STACKS_DIR, and
// no component of the path or of any link on the way is somewhere a stack can
// write. It returns the reason, or "".
func (cm *ComposeManager) dockerPathProblem(written string, id composeBinaryID) string {
	switch {
	case !filepath.IsAbs(written) || !filepath.IsAbs(id.path):
		return fmt.Sprintf("docker at %s is not an absolute path", written)
	case cm.stackControlled(written):
		return fmt.Sprintf("docker resolves under STACKS_DIR (%s)", written)
	case cm.stackControlled(id.path):
		return fmt.Sprintf("docker resolves under STACKS_DIR (%s)", id.path)
	}
	if hop := cm.stackTouchedChain(written); hop != "" {
		return fmt.Sprintf("docker at %s resolves through %s, which a stack can write", written, hop)
	}
	return ""
}

// describeID renders a file identity for a log line.
func describeID(id composeBinaryID) string {
	if id.path == "" {
		return "none"
	}
	return fmt.Sprintf("%s dev=%d ino=%d size=%d mtime=%d", id.path, id.dev, id.ino, id.size, id.mtime)
}

// pinDocker resolves the docker CLI once, at startup. The result (or the error)
// is the identity every later launch is checked against, until a launch finds
// it changed and re-resolves it (refreshDocker).
func (cm *ComposeManager) pinDocker() {
	_, id, err := resolveDockerCLI()
	cm.trust.mu.Lock()
	cm.trust.docker, cm.trust.dockerErr = id, err
	cm.trust.mu.Unlock()
}

// refreshDocker returns the identity of the docker CLI this operation runs. It
// is the pinned one while the file at the pinned path is unchanged. When it
// changed (a package upgrade replaced it, or it moved) docker is resolved the
// way startup does and, if the result passes the trust check (absolute, not
// under STACKS_DIR or a stack-writable component, a regular executable), the pin
// moves to it and one line is logged with both identities. A docker that fails
// the check is refused and the old pin is kept. A manager that never pinned
// docker returns the zero identity.
//
// The identity returned is the one the operation launches: callers pass it to
// verifyDockerID right before each launch, so a swap after this point refuses.
func (cm *ComposeManager) refreshDocker() (composeBinaryID, error) {
	if !cm.trust.init {
		return composeBinaryID{}, nil
	}
	cm.trust.mu.Lock()
	defer cm.trust.mu.Unlock()
	cur, curErr := cm.trust.docker, cm.trust.dockerErr
	if curErr == nil {
		if bin, err := openComposeBinary(cur.path); err == nil {
			same := bin.id == cur
			_ = bin.file.Close()
			if same {
				return cur, nil
			}
		}
	}
	written, id, err := resolveDockerCLI()
	if err != nil {
		return composeBinaryID{}, err
	}
	if problem := cm.dockerPathProblem(written, id); problem != "" {
		return composeBinaryID{}, fmt.Errorf("%w: %s", errStackControlled, problem)
	}
	if curErr != nil || id != cur {
		slog.Info("docker CLI changed; re-pinned", "old", describeID(cur), "new", describeID(id))
	}
	cm.trust.docker, cm.trust.dockerErr = id, nil
	return id, nil
}

// verifyDockerID refuses unless the file at want's path is still the file with
// identity want: the one the operation decided to trust is the one launched.
func verifyDockerID(want composeBinaryID) error {
	bin, err := openComposeBinary(want.path)
	if err != nil {
		return fmt.Errorf("the docker executable %s can't be verified: %w", want.path, err)
	}
	defer func() { _ = bin.file.Close() }()
	if bin.id != want {
		return fmt.Errorf("the docker executable %s changed while the operation was running; retry it", want.path)
	}
	return nil
}

// dockerLaunchPath returns the docker executable a launch outside an operation
// (a version probe) runs: refreshed as refreshDocker does, then checked again
// right before the launch. pinned is false, with an empty path, for a manager
// that never pinned docker: it runs "docker" from PATH as before.
func (cm *ComposeManager) dockerLaunchPath() (path string, pinned bool, err error) {
	if !cm.trust.init {
		return "", false, nil
	}
	id, err := cm.refreshDocker()
	if err != nil {
		return "", true, err
	}
	if err := verifyDockerID(id); err != nil {
		return "", true, err
	}
	return id.path, true, nil
}

// openTrustedDocker opens the docker CLI for a sandboxed launch and returns the
// verified descriptor. With want set (the identity the operation decided to
// trust) it must be that file; with none, a manager that pinned docker gets the
// refreshed pin and one that didn't looks docker up on PATH. A docker that can't
// be resolved wraps sandbox.ErrUnavailable and one under STACKS_DIR wraps
// errStackControlled.
func (cm *ComposeManager) openTrustedDocker(want *composeBinaryID) (*composeBinary, error) {
	if cm.trust.init {
		id := composeBinaryID{}
		if want != nil {
			id = *want
		} else {
			var err error
			if id, err = cm.refreshDocker(); err != nil {
				if errors.Is(err, errStackControlled) {
					return nil, err
				}
				return nil, fmt.Errorf("%w: %w", sandbox.ErrUnavailable, err)
			}
		}
		bin, err := openComposeBinary(id.path)
		if err != nil {
			return nil, fmt.Errorf("%w: the docker CLI: %w", sandbox.ErrUnavailable, err)
		}
		if bin.id != id {
			_ = bin.file.Close()
			return nil, fmt.Errorf("the docker executable %s changed while the operation was running; retry it", id.path)
		}
		return bin, nil
	}
	p, err := exec.LookPath("docker")
	if err != nil {
		return nil, fmt.Errorf("%w: the docker CLI can't be resolved", sandbox.ErrUnavailable)
	}
	if cm.stackControlled(p) {
		return nil, fmt.Errorf("%w: docker at %s", errStackControlled, p)
	}
	resolved, err := composeSandboxResolveDocker(p)
	if err != nil {
		return nil, fmt.Errorf("%w: the docker CLI can't be resolved", sandbox.ErrUnavailable)
	}
	bin, err := openComposeBinary(resolved)
	if err != nil {
		return nil, fmt.Errorf("%w: the docker CLI: %w", sandbox.ErrUnavailable, err)
	}
	return bin, nil
}

// probeEnv is the environment the version probes run with: the child
// environment, DOCKER_CONFIG included, minus the agent's own credentials.
func (cm *ComposeManager) probeEnv() []string {
	return cm.buildEnv()
}

// stackTouchedChain follows path one component at a time, links included, and
// returns the first location along the way that lies under STACKS_DIR, or ""
// when none does. A link inside STACKS_DIR, a link whose target is inside it
// and a path whose own components pass through it all end up named here: each of
// those is something a stack's upload can replace. A chain that can't be
// followed (a loop, too many links) is returned as such, because where it leads
// is not known. A component that doesn't exist ends the walk: the rest is
// lexical.
func (cm *ComposeManager) stackTouchedChain(path string) string {
	return stackTouchedChain(cm.stacksDir, path)
}

// stackTouchedChain is cm.stackTouchedChain for a stacks dir.
func stackTouchedChain(stacksDir, path string) string {
	if stacksDir == "" || path == "" {
		return ""
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return path
	}
	queue := splitPathComponents(abs)
	cur := string(filepath.Separator)
	hops := 0
	for len(queue) > 0 {
		comp := queue[0]
		queue = queue[1:]
		switch comp {
		case "", ".":
			continue
		case "..":
			cur = filepath.Dir(cur)
			continue
		}
		next := filepath.Join(cur, comp)
		if underStacksRoots(stacksDir, next) {
			return next
		}
		st, err := os.Lstat(next)
		if err != nil {
			if os.IsNotExist(err) {
				// Nothing there: the remaining components are lexical.
				cur = next
				continue
			}
			return next
		}
		if st.Mode()&os.ModeSymlink == 0 {
			cur = next
			continue
		}
		hops++
		if hops > maxTrustLinkHops {
			return next
		}
		target, err := os.Readlink(next)
		if err != nil {
			return next
		}
		if filepath.IsAbs(target) {
			cur = string(filepath.Separator)
		}
		queue = append(splitPathComponents(target), queue...)
	}
	return ""
}

// splitPathComponents splits a path on separators, keeping ".." and ".".
func splitPathComponents(p string) []string {
	return strings.Split(p, string(filepath.Separator))
}

// underStacksRoots reports whether path is inside stacksDir, as written, made
// absolute, or with its links followed.
func underStacksRoots(stacksDir, path string) bool {
	if stacksDir == "" {
		return false
	}
	roots := []string{stacksDir}
	if abs, err := filepath.Abs(stacksDir); err == nil {
		roots = append(roots, abs)
	}
	if real, err := filepath.EvalSymlinks(stacksDir); err == nil {
		roots = append(roots, real)
	}
	for _, root := range roots {
		if pathWithin(root, path) {
			return true
		}
	}
	return false
}

// configTrustProblem checks, without running anything, what the agent can know
// about the Docker config before it starts docker: the config dir resolved, the
// dir and its config.json (and the link chain to it) outside STACKS_DIR, and a
// plugin search order that can be determined. It returns the reason Compose is
// refused, or "".
func (cm *ComposeManager) configTrustProblem() string {
	cfg := cm.dockerConfigDir()
	if cfg == "" {
		if cm.trust.init {
			return "the Docker config dir can't be resolved"
		}
		return ""
	}
	if cm.stackControlled(cfg) {
		return fmt.Sprintf("the Docker config dir %s is under STACKS_DIR", cfg)
	}
	if hop := cm.stackTouchedChain(filepath.Join(cfg, "config.json")); hop != "" {
		return fmt.Sprintf("the Docker config %s resolves through %s, which a stack can write", filepath.Join(cfg, "config.json"), hop)
	}
	if _, err := composePluginDirsFor(cfg); err != nil {
		return err.Error()
	}
	return ""
}

// errPluginOrderUnknown wraps the reasons docker's plugin search order can't be
// worked out.
var errPluginOrderUnknown = errors.New("the Docker plugin search order can't be determined")
