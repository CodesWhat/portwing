// SPDX-License-Identifier: MIT

package docker

import (
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/codeswhat/portwing/internal/config"
)

// A relative DOCKER_SOCKET is taken against the agent's working directory.
// Compose runs in the stack directory, and the sandbox takes absolute paths
// only, so both need the path the agent's own client dials.
func TestRelativeDockerSocketReachesCompose(t *testing.T) {
	// Short, for the unix socket path limit on darwin.
	dir, err := os.MkdirTemp("", "lk")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	t.Chdir(dir)
	l, err := net.Listen("unix", "d.sock")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = l.Close() })

	t.Setenv("DOCKER_SOCKET", "d.sock")
	cfg, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	cm := &ComposeManager{dockerSocket: cfg.DockerSocket}
	env := cm.buildEnv()

	if socks := cm.sandboxSockets(env); len(socks) != 1 || !filepath.IsAbs(socks[0]) {
		t.Errorf("sandbox sockets = %q, want one absolute path", socks)
	}
	// As Compose would, from a directory that isn't the agent's.
	cmd := exec.Command("/bin/sh", "-c", `test -S "${DOCKER_HOST#unix://}"`)
	cmd.Dir = t.TempDir()
	cmd.Env = env
	if err := cmd.Run(); err != nil {
		t.Errorf("DOCKER_SOCKET %q doesn't name the socket from a stack directory: %v", cfg.DockerSocket, err)
	}
}
