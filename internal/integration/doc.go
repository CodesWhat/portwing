// SPDX-License-Identifier: MIT

// Package integration holds the build-tagged suites that run Portwing against
// a real container engine: the runner's Docker daemon, or a rootful Podman
// socket for the TestPodman tests. Server tests start Portwing on a random port
// with TOKEN auth pointing at /var/run/docker.sock (or the socket specified by
// PORTWING_TEST_DOCKER_SOCKET) and verify health endpoints, auth enforcement,
// the container list API, Prometheus metrics, MCP protocol, and the SSE events
// stream. Real alpine containers are started and cleaned up so list assertions
// are non-trivial. This untagged file keeps the package loadable without
// -tags=integration, so linters can type-check it.
package integration
