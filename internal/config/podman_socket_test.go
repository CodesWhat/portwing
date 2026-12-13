// SPDX-License-Identifier: MIT

package config

import (
	"strings"
	"testing"
)

func TestPodmanSocketCandidates(t *testing.T) {
	tests := []struct {
		name string
		xdg  string
		uid  int
		want []string
	}{
		{"xdg set", "/run/user/1000", 1000, []string{
			"/run/podman/podman.sock",
			"/run/user/1000/podman/podman.sock",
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

func TestPickDockerSocket(t *testing.T) {
	const (
		dockerSock    = "/var/run/docker.sock"
		podmanRootful = "/run/podman/podman.sock"
		podmanXDG     = "/run/user/1000/podman/podman.sock"
	)
	docker := dockerSocketCandidates("")
	podman := podmanSocketCandidates("/run/user/1000", 1000)

	tests := []struct {
		name       string
		present    []string
		xdg        string
		want       string
		wantPodman bool
	}{
		{"docker only", []string{dockerSock}, "/run/user/1000", dockerSock, false},
		{"podman rootful only", []string{podmanRootful}, "/run/user/1000", podmanRootful, true},
		{"podman rootless via xdg only", []string{podmanXDG}, "/run/user/1000", podmanXDG, true},
		{"both keeps docker", []string{dockerSock, podmanRootful, podmanXDG}, "/run/user/1000", dockerSock, false},
		{"neither falls back to docker default", nil, "/run/user/1000", dockerSock, false},
		{"relative xdg ignored", []string{"run/user/podman/podman.sock"}, "run/user", dockerSock, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			present := map[string]bool{}
			for _, p := range tt.present {
				present[p] = true
			}
			pc := podman
			if tt.xdg != "/run/user/1000" {
				pc = podmanSocketCandidates(tt.xdg, -1)
			}
			got, isPodman := pickDockerSocket(docker, pc, func(p string) bool { return present[p] })
			if got != tt.want || isPodman != tt.wantPodman {
				t.Fatalf("got (%q, %v), want (%q, %v)", got, isPodman, tt.want, tt.wantPodman)
			}
		})
	}
}
