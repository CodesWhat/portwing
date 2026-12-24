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
				if _, err := cm.validateRequest(req); err != nil {
					b.Fatal(err)
				}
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
	for _, c := range []struct {
		name  string
		entry string
		local bool
	}{
		{"registry", "type=registry,ref=example.com/app:cache", false},
		{"local_dest", "type=local,dest=/tmp/cache,mode=max", true},
		{"gha", "type=gha", false},
	} {
		b.Run(c.name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				if localCacheEntry(c.entry, "dest") != c.local {
					b.Fatalf("local = %t, want %t", !c.local, c.local)
				}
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
				if overlapping, unknown := cm.unresolvedFor("team/other/app"); len(overlapping)+len(unknown) != 0 {
					b.Fatalf("unresolvedFor = %v, %v", overlapping, unknown)
				}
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
				if got := unsyncedWithin("/srv/stacks/app"); len(got) != 0 {
					b.Fatalf("unsyncedWithin = %v", got)
				}
			}
		})
	}
}

func BenchmarkComposeHotFoldStackKey(b *testing.B) {
	for _, p := range []string{"/srv/stacks/app", "/srv/stacks/Team/MyApp", "/srv/stacks/Team/Café"} {
		b.Run(p, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				_ = foldStackKey(p)
			}
		})
	}
}

func BenchmarkComposeHotClassicBuilder(b *testing.B) {
	for _, c := range []struct {
		name    string
		env     []string
		classic bool
	}{
		{"env=none", nil, false},
		{"env=buildkit_off", []string{"PATH=/usr/bin", "HOME=/root", "DOCKER_BUILDKIT=0"}, true},
	} {
		b.Run(c.name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				if classicBuilder(c.env) != c.classic {
					b.Fatalf("classic = %t, want %t", !c.classic, c.classic)
				}
			}
		})
	}
}

func BenchmarkComposeHotSameDirectoryAsRoot(b *testing.B) {
	dir := benchStacksDir(b, 1)
	root, err := os.OpenRoot(dir)
	if err != nil {
		b.Fatal(err)
	}
	defer func() { _ = root.Close() }()
	b.ReportAllocs()
	for b.Loop() {
		if sameDirectoryAsRoot(root, dir, "app") {
			b.Fatal("the stack was taken for the stacks directory")
		}
	}
}
