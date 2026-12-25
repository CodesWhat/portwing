// SPDX-License-Identifier: MIT

package config

import (
	"io/fs"
	"runtime"
	"slices"
	"strings"
	"testing"
)

func TestPodmanSocketCandidates(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Podman socket detection is unix-only; candidate paths use unix separators")
	}
	tests := []struct {
		name string
		xdg  string
		uid  int
		want []string
	}{
		{"xdg equals run-user path is deduped", "/run/user/1000", 1000, []string{
			"/run/podman/podman.sock",
			"/run/user/1000/podman/podman.sock",
		}},
		{"xdg differs from run-user path", "/tmp/xdg", 1000, []string{
			"/run/podman/podman.sock",
			"/tmp/xdg/podman/podman.sock",
			"/run/user/1000/podman/podman.sock",
		}},
		{"xdg unset", "", 1000, []string{
			"/run/podman/podman.sock",
			"/run/user/1000/podman/podman.sock",
		}},
		{"xdg relative is ignored", "run/user", 1000, []string{
			"/run/podman/podman.sock",
			"/run/user/1000/podman/podman.sock",
		}},
		{"no uid", "", -1, []string{"/run/podman/podman.sock"}},
		{"root ignores rootless paths", "/run/user/1000", 0, []string{"/run/podman/podman.sock"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := podmanSocketCandidates(tt.xdg, tt.uid)
			if strings.Join(got, "|") != strings.Join(tt.want, "|") {
				t.Fatalf("candidates = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestTrustedPodmanSocket(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Podman socket detection is unix-only")
	}
	const (
		rootless = "/run/user/1000/podman/podman.sock"
		podDir   = "/run/user/1000/podman"
		runDir   = "/run/user/1000"
	)
	sock := func(uid uint32) fileOwnership { return fileOwnership{IsSocket: true, UID: uid} }
	dir := func(uid uint32, shared bool) fileOwnership {
		return fileOwnership{IsDir: true, UID: uid, WritableByOthers: shared}
	}
	rootDir := func() fileOwnership { return dir(0, false) }
	good := map[string]fileOwnership{
		rootless:            sock(1000),
		podDir:              dir(1000, false),
		runDir:              dir(1000, false),
		"/run/user":         rootDir(),
		"/run":              rootDir(),
		"/":                 rootDir(),
		"/run/podman":       rootDir(),
		rootfulPodmanSocket: sock(0),
	}
	with := func(path string, o fileOwnership) map[string]fileOwnership {
		m := map[string]fileOwnership{}
		for k, v := range good {
			m[k] = v
		}
		m[path] = o
		return m
	}
	without := func(path string) map[string]fileOwnership {
		m := with(path, fileOwnership{})
		delete(m, path)
		return m
	}

	tests := []struct {
		name  string
		path  string
		uid   int
		files map[string]fileOwnership
		want  bool
	}{
		{"rootless ok", rootless, 1000, good, true},
		{"rootless missing", rootless, 1000, without(rootless), false},
		{"rootless symlink", rootless, 1000, with(rootless, fileOwnership{IsSymlink: true, IsSocket: true, UID: 1000}), false},
		{"rootless regular file", rootless, 1000, with(rootless, fileOwnership{UID: 1000}), false},
		{"rootless owned by another user", rootless, 1000, with(rootless, sock(1001)), false},
		{"rootless podman dir owned by another user", rootless, 1000, with(podDir, dir(1001, false)), false},
		{"rootless runtime dir owned by another user", rootless, 1000, with(runDir, dir(1001, false)), false},
		{"rootless runtime dir shared-writable", rootless, 1000, with(runDir, dir(1000, true)), false},
		{"rootless podman dir shared-writable", rootless, 1000, with(podDir, dir(1000, true)), false},
		{"rootless runtime dir is symlink", rootless, 1000, with(runDir, fileOwnership{IsSymlink: true, IsDir: true, UID: 1000}), false},
		{"rootless runtime dir missing", rootless, 1000, without(runDir), false},
		{"rootless runtime dir sticky shared-writable", rootless, 1000, with(runDir, fileOwnership{IsDir: true, UID: 1000, WritableByOthers: true, Sticky: true}), false},
		{"rootless podman dir sticky shared-writable", rootless, 1000, with(podDir, fileOwnership{IsDir: true, UID: 1000, WritableByOthers: true, Sticky: true}), false},
		{"rootless runtime dir owned by root", rootless, 1000, with(runDir, rootDir()), false},
		{"rootless podman dir owned by root", rootless, 1000, with(podDir, rootDir()), false},
		{"rootless as root", rootless, 0, good, false},
		{"shared writable non-sticky ancestor", rootless, 1000, with("/run", fileOwnership{IsDir: true, UID: 0, WritableByOthers: true}), false},
		{"shared writable sticky ancestor", rootless, 1000, with("/run/user", fileOwnership{IsDir: true, UID: 0, WritableByOthers: true, Sticky: true}), true},
		{"symlinked ancestor", rootless, 1000, with("/run/user", fileOwnership{IsSymlink: true, IsDir: true, UID: 0}), false},
		{"ancestor owned by another user", rootless, 1000, with("/run", dir(1001, false)), false},
		{"ancestor owned by the agent user", rootless, 1000, with("/run/user", dir(1000, false)), true},
		{"root dir missing", rootless, 1000, without("/"), false},
		{"rootful ok", rootfulPodmanSocket, 1000, good, true},
		{"rootful owned by user", rootfulPodmanSocket, 1000, with(rootfulPodmanSocket, sock(1000)), false},
		{"rootful symlink", rootfulPodmanSocket, 0, with(rootfulPodmanSocket, fileOwnership{IsSymlink: true, IsSocket: true}), false},
		{"rootful regular file", rootfulPodmanSocket, 0, with(rootfulPodmanSocket, fileOwnership{}), false},
		{"rootful shared writable ancestor", rootfulPodmanSocket, 1000, with("/run/podman", dir(0, true)), false},
		{"rootful symlinked run", rootfulPodmanSocket, 1000, with("/run", fileOwnership{IsSymlink: true, IsDir: true}), false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			lstat := func(p string) (fileOwnership, bool) {
				o, ok := tt.files[p]
				return o, ok
			}
			if got := trustedPodmanSocket(tt.path, tt.uid, lstat); got != tt.want {
				t.Fatalf("trustedPodmanSocket = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestDetectDockerSocketWith(t *testing.T) {
	const (
		dockerSock    = "/var/run/docker.sock"
		dockerRun     = "/run/docker.sock"
		homeSock      = "/home/u/.docker/run/docker.sock"
		podmanRootful = "/run/podman/podman.sock"
		podmanXDG     = "/run/user/1000/podman/podman.sock"
	)
	both := []string{podmanRootful, podmanXDG}

	tests := []struct {
		name     string
		present  []string
		podman   []string
		connects []string
		want     string
		dialled  []string
		log      string
		denied   []string
	}{
		{"refusing docker beats working podman", []string{dockerSock}, both, both, dockerSock, nil, "", nil},
		{"refusing system docker beats accepting home docker", []string{dockerSock, homeSock}, both, []string{homeSock, podmanRootful}, dockerSock, nil, "", nil},
		{"first existing docker in order", []string{homeSock, dockerRun}, nil, []string{dockerRun}, homeSock, nil, "", nil},
		{"first podman that connects", nil, both, both, podmanRootful, []string{podmanRootful}, "using a Podman socket", nil},
		{"connecting podman preferred", nil, both, []string{podmanXDG}, podmanXDG, both, "using a Podman socket", nil},
		{"first podman when none connects", nil, both, nil, podmanRootful, both, "no Podman socket accepted a connection", nil},
		{"default", nil, nil, nil, dockerSock, nil, "", nil},
		{"uninspectable /var/run beats working podman", nil, both, both, dockerSock, nil, "", []string{dockerSock}},
		{"uninspectable /run beats working podman", nil, both, both, dockerRun, nil, "", []string{dockerRun}},
		{"first uninspectable system path", nil, both, both, dockerSock, nil, "", []string{dockerSock, dockerRun}},
		{"uninspectable home path counts as absent", nil, both, both, podmanRootful, []string{podmanRootful}, "using a Podman socket", []string{homeSock}},
		{"existing later candidate beats uninspectable system path", []string{homeSock}, both, both, homeSock, nil, "", []string{dockerSock}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			logs := captureDetectLog(t)
			var dialled []string
			got := detectDockerSocketWith("/home/u", tt.podman,
				func(p string) error {
					switch {
					case slices.Contains(tt.present, p):
						return nil
					case slices.Contains(tt.denied, p):
						return &fs.PathError{Op: "stat", Path: p, Err: fs.ErrPermission}
					}
					return &fs.PathError{Op: "stat", Path: p, Err: fs.ErrNotExist}
				},
				func(p string) bool {
					dialled = append(dialled, p)
					return slices.Contains(tt.connects, p)
				})
			if got != tt.want {
				t.Fatalf("got %q, want %q", got, tt.want)
			}
			if !slices.Equal(dialled, tt.dialled) {
				t.Fatalf("dialled %v, want %v", dialled, tt.dialled)
			}
			if tt.log == "" {
				if logs.Len() != 0 {
					t.Fatalf("log = %q, want none", logs.String())
				}
				return
			}
			if !strings.Contains(logs.String(), tt.log) || !strings.Contains(logs.String(), "socket="+got) {
				t.Fatalf("log = %q, want %q naming %q", logs.String(), tt.log, got)
			}
		})
	}
}
