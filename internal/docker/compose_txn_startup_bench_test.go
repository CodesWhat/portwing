// SPDX-License-Identifier: MIT

package docker

import (
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

// benchRealGuard puts the compose input guard a recovery runs in place of the
// accept-everything stub the test package installs. It does nothing on a tree
// whose recovery has no such guard; a tree that has one replaces it (see
// compose_txn_recovery_guard_bench_test.go).
var benchRealGuard = func(testing.TB) {}

// startupFile is one file of a leftover operation directory, read once.
type startupFile struct {
	name string
	data []byte
}

// startupLoad reads a template operation directory, with its journal's state
// replaced when state is not "".
func startupLoad(b *testing.B, template, state string) []startupFile {
	b.Helper()
	entries, err := os.ReadDir(template)
	if err != nil {
		b.Fatal(err)
	}
	var files []startupFile
	for _, e := range entries {
		data, err := os.ReadFile(filepath.Join(template, e.Name()))
		if err != nil {
			b.Fatal(err)
		}
		if e.Name() == txnJournalName && state != "" {
			data = startupSetState(b, data, state)
		}
		files = append(files, startupFile{e.Name(), data})
	}
	return files
}

// startupSetState returns a journal's bytes with its state replaced.
func startupSetState(b *testing.B, data []byte, state string) []byte {
	b.Helper()
	var j txnJournal
	if err := json.Unmarshal(data, &j); err != nil {
		b.Fatal(err)
	}
	j.State = state
	out, err := json.Marshal(j)
	if err != nil {
		b.Fatal(err)
	}
	return out
}

// startupWrite makes operation directory number idx under the transaction
// directory.
func startupWrite(b *testing.B, base string, idx int, files []startupFile) {
	b.Helper()
	var id [8]byte
	id[0], id[6], id[7] = 0xe1, byte(idx>>8), byte(idx)
	dir := filepath.Join(base, hex.EncodeToString(id[:]))
	if err := os.Mkdir(dir, 0o700); err != nil {
		b.Fatal(err)
	}
	for _, f := range files {
		if err := os.WriteFile(filepath.Join(dir, f.name), f.data, 0o600); err != nil {
			b.Fatal(err)
		}
	}
}

// startupLeftover is the leftover of an interrupted update of the stack named
// own, moved to a template directory.
func startupLeftover(b *testing.B, r *txnBenchRig, own string) string {
	b.Helper()
	t := &stackTxn{}
	if _, err := t.open(r.cm); err != nil {
		b.Fatal(err)
	}
	if err := t.setOwn(own); err != nil {
		b.Fatal(err)
	}
	first := r.begin(b, t)
	r.stage(b, t, first)
	r.replace(b, t, first)
	opDir := t.opDir
	t.finish()
	template := filepath.Join(b.TempDir(), "template-"+own)
	if err := os.Rename(opDir, template); err != nil {
		b.Fatal(err)
	}
	return template
}

// BenchmarkStartupRecovery is the whole startup scan (RecoverComposeTxns) over
// a stacks directory where 1 or 16 different stacks each have one interrupted
// update, which is what an agent restarted in the middle of several operations
// finds. Each case is the same kind of leftover in every stack:
//
//	roll_forward  every file applied: kept, and checked by the compose guard
//	              where the tree has one
//	rolling_back  a rollback that didn't finish: every file restored
//
// The stacks are reset before each scan and checked after it, so the scan can't
// drift onto another recovery path.
func BenchmarkStartupRecovery(b *testing.B) {
	const files = 1
	for _, c := range []struct {
		name  string
		state string
		after func(int) bool
	}{
		{"roll_forward", "", func(int) bool { return true }},
		{"rolling_back", txnRollingBack, func(int) bool { return false }},
	} {
		for _, stacks := range []int{1, 16} {
			b.Run(fmt.Sprintf("stacks=%d/%s", stacks, c.name), func(b *testing.B) {
				r := newTxnBenchRig(b, txnBenchCase{name: "startup", n: files}, benchSyncModes[0].set)
				benchRealGuard(b)
				orig := map[string][]byte{}
				for rel, data := range r.data {
					orig[rel] = data
					r.data[rel] = append(append([]byte{}, data...), "# applied\n"...)
				}
				for i := range r.files {
					r.files[i].data = r.data[r.files[i].rel]
				}
				names := make([]string, stacks)
				loaded := make([][]startupFile, stacks)
				for i := range names {
					names[i] = "app"
					if i > 0 {
						names[i] = fmt.Sprintf("stack%03d", i)
						benchSeedStack(b, filepath.Join(r.stacks, names[i]), files)
					}
					loaded[i] = startupLoad(b, startupLeftover(b, r, names[i]), c.state)
				}
				reset := func(applied bool) {
					for _, name := range names {
						for rel := range orig {
							content := orig[rel]
							if applied {
								content = r.data[rel]
							}
							if err := os.WriteFile(filepath.Join(r.stacks, name, rel), content, 0o640); err != nil {
								b.Fatal(err)
							}
						}
					}
				}
				if err := os.MkdirAll(r.cm.txnDir, 0o700); err != nil {
					b.Fatal(err)
				}
				b.ReportAllocs()
				for b.Loop() {
					b.StopTimer()
					reset(true)
					for i, f := range loaded {
						startupWrite(b, r.cm.txnDir, i, f)
					}
					r.start(b)
					r.cm.RecoverComposeTxns()
					r.stop(b)
					if left, _ := os.ReadDir(r.cm.txnDir); len(left) != 0 {
						b.Fatalf("%d entries left in the transaction directory", len(left))
					}
					for _, name := range names {
						for rel := range orig {
							want := orig[rel]
							if c.after(0) {
								want = r.data[rel]
							}
							got, err := os.ReadFile(filepath.Join(r.stacks, name, rel))
							if err != nil {
								b.Fatal(err)
							}
							if string(got) != string(want) {
								b.Fatalf("%s/%s: the scan left the stack with the wrong content, so it took another recovery path", name, rel)
							}
						}
					}
					b.StartTimer()
				}
				r.report(b)
			})
		}
	}
}
