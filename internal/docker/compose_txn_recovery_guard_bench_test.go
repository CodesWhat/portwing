// SPDX-License-Identifier: MIT

package docker

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

// The recovery guard and the displaced-file paths exist only on trees from the
// guard on, so these benchmarks do not compile on an older one. Their cases
// are compared to the nearest case of BenchmarkTxnRecovery there:
// roll_forward_guard to roll_forward, restore_displaced and
// restore_displaced_kept to rolling_back.

func init() {
	benchRealGuard = func(tb testing.TB) {
		orig := recoveryGuard
		recoveryGuard = (*ComposeManager).guardInterrupted
		tb.Cleanup(func() { recoveryGuard = orig })
	}
}

// BenchmarkTxnRecoveryGuard is the startup scan paths BenchmarkTxnRecovery
// can't reach under the test package's stub guard and with nothing racing the
// restore. The scan's guard calls and displaced restores are counted and
// checked, so a case that stops taking its path fails instead of reporting.
//
//	roll_forward_guard       every file applied: the real compose guard loads the
//	                         stack before the files are kept
//	restore_displaced        a rollback: each restored file's live copy is renamed
//	                         aside, compared with the journal and unlinked
//	restore_displaced_kept   the same, with the live file changed just before it
//	                         is moved aside, so its bytes are copied into the
//	                         operation directory, which is then retained
//
// All the copies share one stack, so the restore cases are measured at one
// leftover: the first restores and the rest find the stack already restored.
func BenchmarkTxnRecoveryGuard(b *testing.B) {
	type guardCase struct {
		name      string
		state     string
		files     []int
		leftovers []int
		guard     bool
		displace  bool
		change    bool
	}
	cases := []guardCase{
		{"roll_forward_guard", "", []int{1, 20}, []int{1, 50}, true, false, false},
		{"restore_displaced", txnRollingBack, []int{1, 20}, []int{1}, false, true, false},
		{"restore_displaced_kept", txnRollingBack, []int{1, 20}, []int{1}, false, true, true},
	}
	for _, c := range cases {
		for _, files := range c.files {
			for _, n := range c.leftovers {
				b.Run(fmt.Sprintf("sync=real/leftovers=%d/%s/files=%d", n, c.name, files), func(b *testing.B) {
					r := newTxnBenchRig(b, txnBenchCase{name: "recovery", n: files}, benchSyncModes[0].set)
					guardCalls := 0
					origGuard := recoveryGuard
					recoveryGuard = func(cm *ComposeManager, own string, pin *os.File) error {
						guardCalls++
						if c.guard {
							return (*ComposeManager).guardInterrupted(cm, own, pin)
						}
						return origGuard(cm, own, pin)
					}
					b.Cleanup(func() { recoveryGuard = origGuard })
					displaced := 0
					origHook := txnBeforeDisplace
					txnBeforeDisplace = func(rel string) {
						displaced++
						if c.change {
							live := filepath.Join(r.stacks, "app", rel)
							if err := os.WriteFile(live, []byte("# changed while the update was undone\n"), 0o640); err != nil {
								b.Fatal(err)
							}
						}
					}
					b.Cleanup(func() { txnBeforeDisplace = origHook })

					orig := map[string][]byte{}
					for rel, data := range r.data {
						orig[rel] = data
						r.data[rel] = append(append([]byte{}, data...), "# applied\n"...)
					}
					for i := range r.files {
						r.files[i].data = r.data[r.files[i].rel]
					}
					template := txnLeftover(b, r)
					retained := r.cm.retainedDir()
					b.ReportAllocs()
					for b.Loop() {
						b.StopTimer()
						txnSetStack(b, r, orig, func(int) bool { return true })
						txnCloneLeftovers(b, r, template, n, c.state)
						if err := os.RemoveAll(retained); err != nil {
							b.Fatal(err)
						}
						guardCalls, displaced = 0, 0
						r.start(b)
						r.cm.RecoverComposeTxns()
						r.stop(b)
						if left, _ := os.ReadDir(r.cm.txnDir); len(left) != 0 {
							b.Fatalf("%d entries left in the transaction directory", len(left))
						}
						wantStack := func(i int) bool { return !c.displace }
						txnCheckStack(b, r, orig, wantStack)
						if c.guard && guardCalls != n {
							b.Fatalf("the compose guard ran %d times for %d leftovers", guardCalls, n)
						}
						if !c.guard && guardCalls != 0 {
							b.Fatalf("the compose guard ran %d times in a rollback", guardCalls)
						}
						if c.displace && displaced != files {
							b.Fatalf("%d files were moved aside, want %d", displaced, files)
						}
						if c.change {
							kept, err := filepath.Glob(filepath.Join(retained, "*", txnDisplacedKeepDir, "*"))
							if err != nil || len(kept) == 0 {
								b.Fatalf("no displaced copy was kept in the retained directory (%v)", err)
							}
						}
						b.StartTimer()
					}
					r.report(b)
				})
			}
		}
	}
}
