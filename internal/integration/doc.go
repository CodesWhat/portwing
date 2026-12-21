// SPDX-License-Identifier: MIT

// Package integration runs the Portwing server against the runner's real
// Docker daemon. Each test starts a Portwing server on a random port with
// TOKEN auth pointing at /var/run/docker.sock (or the socket specified by
// PORTWING_TEST_DOCKER_SOCKET). Tests verify: health endpoints, auth
// enforcement, container list API, Prometheus metrics, MCP protocol, and
// the SSE events stream. A real alpine container is started and cleaned up
// so list assertions are non-trivial.
package integration
