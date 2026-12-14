// SPDX-License-Identifier: MIT

package docker

import (
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// This file is the harness for comparing Compose stack handling across
// versions: it uses only the manager's own entry points (Execute and
// writeStackFiles) and fields that exist on every line, so it can be copied
// unchanged into an older checkout. The stage-level benchmarks live in the
// compose_*_bench_test.go files that name internals of the guard, the sandbox
// and the transaction journal.

// benchQuietLog sends slog to nowhere for the benchmark: recovery and the
// sweep log a line per directory, which would swamp the timing and the output.
func benchQuietLog(b testing.TB) {
	b.Helper()
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(io.Discard, nil)))
	b.Cleanup(func() { slog.SetDefault(old) })
}

// benchSyncModes are the durability settings a benchmark runs under. "real"
// puts the production fsync back (the tests default it to a no-op). "off" turns the tree's fsyncs into no-ops where it has
// the hook (benchFsyncOff, per tree), so what is left is the CPU, allocation
// and syscall cost around them. A tree with no fsync runs both the same.
var benchSyncModes = []struct {
	name string
	set  func(testing.TB)
}{
	{"real", useRealFsync},
	{"off", benchFsyncOff},
}

const benchComposeYAML = "services:\n  web:\n    image: nginx:stable\n"

// benchStackFiles is a request's file map: compose.yaml plus n-1 small env
// files in a subdirectory, 1 KiB each.
func benchStackFiles(n int) map[string]string {
	files := map[string]string{"compose.yaml": benchComposeYAML}
	pad := strings.Repeat("K=v\n", 256)
	for i := 1; i < n; i++ {
		files[fmt.Sprintf("conf/f%03d.env", i)] = pad
	}
	return files
}

// benchFakeCompose writes a standalone Compose that exits 0, the cheapest
// process Execute can launch, so what the benchmark measures is the manager's
// own work around it.
func benchFakeCompose(b testing.TB) string {
	b.Helper()
	bin := filepath.Join(b.TempDir(), "docker-compose")
	if err := os.WriteFile(bin, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		b.Fatal(err)
	}
	return bin
}

// benchStacksDir is a stacks directory with the stack "app" holding n files.
func benchStacksDir(b testing.TB, n int) string {
	b.Helper()
	// Resolve the temp dir so a symlinked /var does not add a link to every
	// path the manager walks.
	dir, err := filepath.EvalSymlinks(b.TempDir())
	if err != nil {
		b.Fatal(err)
	}
	benchSeedStack(b, filepath.Join(dir, "app"), n)
	return dir
}

func benchSeedStack(b testing.TB, stack string, n int) {
	b.Helper()
	for rel, content := range benchStackFiles(n) {
		path := filepath.Join(stack, rel)
		if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
			b.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o640); err != nil {
			b.Fatal(err)
		}
	}
}

// BenchmarkComposeStackWrite is the stack file write alone, through
// writeStackFiles, with the stack already holding the same n files (a
// redeploy: every file is replaced) and with a stack that does not exist yet
// (a first deploy).
func BenchmarkComposeStackWrite(b *testing.B) {
	benchQuietLog(b)
	for _, mode := range benchSyncModes {
		for _, n := range []int{1, 20, 200} {
			b.Run(fmt.Sprintf("sync=%s/replace/files=%d", mode.name, n), func(b *testing.B) {
				mode.set(b)
				dir := benchStacksDir(b, n)
				cm := &ComposeManager{stacksDir: dir, composeBin: benchFakeCompose(b)}
				req := ComposeRequest{StackName: "app", Operation: "up", Files: benchStackFiles(n)}
				fsyncs := benchCountFsyncs(b)
				b.ReportAllocs()
				for b.Loop() {
					if err := cm.writeStackFiles(req); err != nil {
						b.Fatal(err)
					}
				}
				benchReportFsyncs(b, fsyncs)
			})
			b.Run(fmt.Sprintf("sync=%s/create/files=%d", mode.name, n), func(b *testing.B) {
				mode.set(b)
				dir := benchStacksDir(b, 1)
				cm := &ComposeManager{stacksDir: dir, composeBin: benchFakeCompose(b)}
				req := ComposeRequest{StackName: "app", Operation: "up", Files: benchStackFiles(n)}
				fsyncs := benchCountFsyncs(b)
				b.ReportAllocs()
				i := 0
				for b.Loop() {
					i++
					req.StackName = fmt.Sprintf("new%06d", i)
					if err := cm.writeStackFiles(req); err != nil {
						b.Fatal(err)
					}
				}
				benchReportFsyncs(b, fsyncs)
			})
		}
	}
}

// benchReportFsyncs adds the fsync count per operation to the result, when the
// tree counts them.
func benchReportFsyncs(b *testing.B, count func() int64) {
	b.Helper()
	if n := count(); n > 0 {
		b.ReportMetric(float64(n)/float64(b.N), "fsyncs/op")
	}
}

// BenchmarkComposeStackExecute is a whole `up` through Execute against a fake
// Compose that exits at once: stack lock, file write, input checks and the
// process launch. files=0 sends no files, so it is the cost of an operation
// that only launches.
func BenchmarkComposeStackExecute(b *testing.B) {
	benchQuietLog(b)
	for _, mode := range benchSyncModes {
		for _, n := range []int{0, 1, 20, 200} {
			b.Run(fmt.Sprintf("sync=%s/files=%d", mode.name, n), func(b *testing.B) {
				mode.set(b)
				seed := n
				if seed == 0 {
					seed = 1
				}
				dir := benchStacksDir(b, seed)
				cm := &ComposeManager{stacksDir: dir, composeBin: benchFakeCompose(b)}
				req := ComposeRequest{StackName: "app", Operation: "up"}
				if n > 0 {
					req.Files = benchStackFiles(n)
				}
				fsyncs := benchCountFsyncs(b)
				b.ReportAllocs()
				for b.Loop() {
					resp, err := cm.Execute(b.Context(), req)
					if err != nil || !resp.Success {
						b.Fatalf("Execute = %+v, %v", resp, err)
					}
				}
				benchReportFsyncs(b, fsyncs)
			})
		}
	}
}
