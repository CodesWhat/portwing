// SPDX-License-Identifier: MIT

package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"

	"github.com/codeswhat/portwing/internal/docker"
)

// runComposeLoad implements the hidden `portwing compose-load` subcommand. The
// agent runs it through the compose-exec launcher, so it starts inside the
// Landlock sandbox, and it runs the compose input guard there: the guard's own
// project loading opens files, and those opens are confined. It reads a JSON
// docker.ComposeLoadRequest from stdin, takes the environment from its own
// process environment, and writes one JSON docker.ComposeLoadResponse to stdout,
// a plan or the guard's refusal. Both exit 0. A request it can't read or an
// output it can't write exits 1, which the caller counts as a failed load. The
// subcommand is left out of the usage text on purpose.
func runComposeLoad(args []string, stdin io.Reader, stdout, stderr io.Writer, env []string) int {
	if len(args) != 0 {
		fmt.Fprintln(stderr, "portwing compose-load: takes no arguments")
		return 2
	}
	resp, err := docker.RunComposeLoad(context.Background(), stdin, env)
	if err != nil {
		fmt.Fprintf(stderr, "portwing compose-load: %v\n", err)
		return 1
	}
	if err := json.NewEncoder(stdout).Encode(resp); err != nil {
		fmt.Fprintf(stderr, "portwing compose-load: %v\n", err)
		return 1
	}
	return 0
}

// composeLoadEnv is the environment the loader runs the guard with.
func composeLoadEnv() []string { return os.Environ() }
