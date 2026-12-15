// SPDX-License-Identifier: MIT

package docker

import (
	"fmt"
	"os"
	"testing"
)

// BenchmarkComposeHotValidateRequest is the per-request compose validation.
func BenchmarkComposeHotValidateRequest(b *testing.B) {
	for _, nf := range []int{0, 3} {
		b.Run(fmt.Sprintf("files=%d", nf), func(b *testing.B) {
			dir := benchStacksDir(b, 1)
			cm := &ComposeManager{stacksDir: dir}
			req := ComposeRequest{StackName: "app", Operation: "up"}
			if nf > 0 {
				req.Files = benchStackFiles(nf)
			}
			if _, err := cm.validateRequest(req); err != nil {
				b.Fatal(err)
			}
			b.ReportAllocs()
			for b.Loop() {
				_, _ = cm.validateRequest(req)
			}
		})
	}
}

// BenchmarkComposeHotAcquireStack is lock acquire and release on one stack key.
func BenchmarkComposeHotAcquireStack(b *testing.B) {
	for _, key := range []string{"/srv/stacks/app", "/srv/stacks/Team/MyApp/Café"} {
		b.Run(key, func(b *testing.B) {
			cm := &ComposeManager{stacksDir: "/srv/stacks"}
			b.ReportAllocs()
			for b.Loop() {
				unlock, err := cm.lockStack(b.Context(), key)
				if err != nil {
					b.Fatal(err)
				}
				unlock()
			}
		})
	}
}

func BenchmarkComposeHotLocalCacheEntry(b *testing.B) {
	for _, e := range []string{
		"type=registry,ref=example.com/app:cache",
		"type=local,dest=/tmp/cache,mode=max",
		"type=gha",
	} {
		b.Run(e, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				_ = localCacheEntry(e, "dest")
			}
		})
	}
}

func BenchmarkComposeHotUnresolvedFor(b *testing.B) {
	for _, n := range []int{0, 10, 200} {
		b.Run(fmt.Sprintf("pending=%d", n), func(b *testing.B) {
			cm := &ComposeManager{txnPending: map[string]string{}}
			for i := range n {
				cm.txnPending[fmt.Sprintf("op%04d", i)] = fmt.Sprintf("team/Stack%04d", i)
			}
			b.ReportAllocs()
			for b.Loop() {
				_, _ = cm.unresolvedFor("team/other/app")
			}
		})
	}
}

func BenchmarkComposeHotUnsyncedWithin(b *testing.B) {
	for _, n := range []int{0, 20} {
		b.Run(fmt.Sprintf("dirs=%d", n), func(b *testing.B) {
			txnUnsynced.Lock()
			old := txnUnsynced.dirs
			txnUnsynced.dirs = map[string]bool{}
			for i := range n {
				txnUnsynced.dirs[fmt.Sprintf("/srv/stacks/dir%03d", i)] = true
			}
			txnUnsynced.Unlock()
			b.Cleanup(func() { txnUnsynced.Lock(); txnUnsynced.dirs = old; txnUnsynced.Unlock() })
			b.ReportAllocs()
			for b.Loop() {
				_ = unsyncedWithin("/srv/stacks/app")
			}
		})
	}
}

// SPDX-License-Identifier: MIT

func BenchmarkComposeHotFoldStackKey(b *testing.B) {
	for _, p := range []string{"/srv/stacks/app", "/srv/stacks/Team/MyApp", "/srv/stacks/Team/Café"} {
		b.Run(p, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				_ = foldStackKey(p)
			}
		})
	}
}

func BenchmarkComposeHotClassicBuilder(b *testing.B) {
	for _, env := range [][]string{nil, {"PATH=/usr/bin", "HOME=/root", "DOCKER_BUILDKIT=0"}} {
		b.Run("", func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				_ = classicBuilder(env)
			}
		})
	}
}

func BenchmarkComposeHotSameDirectoryAsRoot(b *testing.B) {
	dir := benchStacksDir(b, 1)
	root, err := openRootForBench(dir)
	if err != nil {
		b.Fatal(err)
	}
	defer func() { _ = root.Close() }()
	b.ReportAllocs()
	for b.Loop() {
		_ = sameDirectoryAsRoot(root, dir, "app")
	}
}

// SPDX-License-Identifier: MIT

func openRootForBench(dir string) (*os.Root, error) { return os.OpenRoot(dir) }
