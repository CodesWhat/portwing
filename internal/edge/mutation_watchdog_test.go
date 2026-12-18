// SPDX-License-Identifier: MIT

package edge

import (
	"flag"
	"fmt"
	"os"
	"testing"
	"time"
)

// watchdogShare is the part of go test's -timeout this package spends before it
// gives up on its own run. Gremlins passes a -timeout of its per-mutant budget
// plus two seconds and cancels the whole run at the budget, so a mutant that
// leaves a handler spinning or a test blocked is scored TIMED OUT, neither
// killed nor lived, even when tests have already failed. Exiting non-zero a
// quarter of the way early reports that hang as the failure it is. Edge's
// integration runs finish in under a minute against -timeout=10m, so the
// watchdog builds under every tag.
const watchdogShare = 0.75

// TestMain fails the package run when it outlives its watchdog share of the go
// test deadline. A hung run is a detected mutant, not an unknown one. Outside
// Gremlins the limit is 75% of the default 10m deadline, which a healthy run
// never approaches.
func TestMain(m *testing.M) {
	flag.Parse()
	os.Exit(runWithWatchdog(m))
}

func runWithWatchdog(m *testing.M) int {
	done := make(chan int, 1)
	go func() { done <- m.Run() }()

	limit := watchdogLimit()
	if limit <= 0 {
		return <-done
	}
	timer := time.NewTimer(limit)
	defer timer.Stop()
	select {
	case code := <-done:
		return code
	case <-timer.C:
		fmt.Fprintf(os.Stderr, "FAIL\tinternal/edge\ttests still running after %s; treating the hang as a failure\n", limit)
		return 1
	}
}

func watchdogLimit() time.Duration {
	// Fuzz and benchmark runs keep their own deadline. A monthly fuzz leg sets
	// -timeout a little above its fuzztime, so 75% of it would cut the leg short.
	for _, name := range []string{"test.fuzz", "test.bench"} {
		if g := flag.Lookup(name); g != nil && g.Value.String() != "" {
			return 0
		}
	}
	f := flag.Lookup("test.timeout")
	if f == nil {
		return 0
	}
	deadline, err := time.ParseDuration(f.Value.String())
	if err != nil || deadline <= 0 {
		return 0
	}
	return time.Duration(float64(deadline) * watchdogShare)
}
