// SPDX-License-Identifier: MIT

package docker

import (
	"os"
	"testing"
)

// The monthly job has 20 minutes per package, and sync times on a real disk
// are too noisy for its 15% gate, so the slow variants run only on request:
//
//	PORTWING_BENCH_FULL=1 go test -run='^$' -bench=. -benchmem -count=5 -timeout=3h ./internal/docker

// benchRun registers the sub-benchmark when it is in the default set or the
// full set was asked for. A variant left out isn't listed at all.
func benchRun(b *testing.B, inDefault bool, name string, f func(*testing.B)) {
	b.Helper()
	if inDefault || os.Getenv("PORTWING_BENCH_FULL") == "1" {
		b.Run(name, f)
	}
}
