// SPDX-License-Identifier: MIT

package auth

import (
	"encoding/json"
	"io"
	"log/slog"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

// fuzzMarksStart is the pinned cache start the replay-marks fuzz target loads
// against. It is a plausible wall-clock second, so a ceiling computed from it
// is positive and any overflow shows as a wrap.
const fuzzMarksStart = 1800000000

// FuzzLoadReplayMarks writes arbitrary bytes as replay-marks.json and loads
// them through EnableReplayMarks, the path the agent takes at startup. The file
// is untrusted input: a corrupt or hostile one must never loosen replay
// protection. The target checks that:
//
//   - loading never panics and always installs a marks store;
//   - a file the documented rules reject (bad JSON, version other than 1,
//     window below 1, a malformed key ID, a mark at or below zero) leaves no
//     mark enforced;
//   - a mark within the file's skew window of the start is enforced for every
//     timestamp at or below it, including zero, negative and MinInt64, and
//     never above it, so a huge window or mark cannot overflow into dropping
//     it;
//   - a mark past that ceiling is the only kind ignored;
//   - a key with no mark is never refused;
//   - loading the same bytes twice gives the same marks and window, and the
//     cache's start is untouched.
func FuzzLoadReplayMarks(f *testing.F) {
	f.Add([]byte(nil))
	f.Add([]byte(""))
	f.Add([]byte("{"))
	f.Add([]byte("null"))
	f.Add([]byte("[]"))
	f.Add([]byte(`{}`))
	f.Add([]byte(`{"version":1,"window":60,"marks":{"0123456789abcdef":1800000030`))
	f.Add([]byte(`{"version":1,"window":60,"marks":{}}`))
	f.Add([]byte(`{"version":1,"window":60,"marks":null}`))
	f.Add([]byte(`{"version":1,"window":60,"marks":{"0123456789abcdef":1800000030}}`))
	f.Add([]byte(`{"version":2,"window":60,"marks":{"0123456789abcdef":1800000030}}`))
	f.Add([]byte(`{"version":1,"window":0,"marks":{"0123456789abcdef":1800000030}}`))
	f.Add([]byte(`{"version":1,"window":-5,"marks":{"0123456789abcdef":1800000030}}`))
	f.Add([]byte(`{"version":"1","window":"60","marks":[]}`))
	f.Add([]byte(`{"version":1,"window":60,"marks":{"0123456789abcdef":"1800000030"}}`))
	f.Add([]byte(`{"version":1,"window":60,"marks":{"0123456789abcdef":1.5e9}}`))
	f.Add([]byte(`{"version":1,"window":60,"marks":{"0123456789abcdef":0}}`))
	f.Add([]byte(`{"version":1,"window":60,"marks":{"0123456789abcdef":-1}}`))
	f.Add([]byte(`{"version":1,"window":60,"marks":{"0123456789abcdef":-9223372036854775808}}`))
	f.Add([]byte(`{"version":1,"window":60,"marks":{"0123456789abcdef":9223372036854775807}}`))
	f.Add([]byte(`{"version":1,"window":60,"marks":{"0123456789abcdef":9223372036854775808}}`))
	f.Add([]byte(`{"version":1,"window":9223372036854775807,"marks":{"0123456789abcdef":1800000030}}`))
	f.Add([]byte(`{"version":1,"window":9223372036854775807,"marks":{"0123456789abcdef":9223372036854775807}}`))
	f.Add([]byte(`{"version":1,"window":4611686018427387904,"marks":{"0123456789abcdef":4611686020227387904}}`))
	f.Add([]byte(`{"version":1,"window":99999999999999999999,"marks":{"0123456789abcdef":1800000030}}`))
	f.Add([]byte(`{"version":1,"window":60,"marks":{"0123456789abcdef":1800000030,"0123456789abcdef":1}}`))
	f.Add([]byte(`{"version":1,"window":60,"window":0,"marks":{"0123456789abcdef":1800000030}}`))
	f.Add([]byte(`{"version":1,"window":60,"marks":{"0123456789abcdef":1800000030},"extra":{"a":[1,2,3]}}`))
	f.Add([]byte(`{"version":1,"window":60,"marks":{"0123456789ABCDEF":1800000030}}`))
	f.Add([]byte(`{"version":1,"window":60,"marks":{"short":1800000030}}`))
	f.Add([]byte(`{"version":1,"window":60,"marks":{"":1800000030}}`))
	f.Add([]byte(`{"version":1,"window":60,"marks":{"` + strings.Repeat("a", 4096) + `":1800000030}}`))
	f.Add([]byte(`{"version":1,"window":60,"marks":{"0123456789abcdef":1800000030,"fedcba9876543210":1700000000,"1111111111111111":1900000000}}`))
	// A valid file padded to exactly the size limit loads; one byte more is refused.
	const markedFile = `{"version":1,"window":60,"marks":{"0123456789abcdef":1800000030}}`
	f.Add([]byte(markedFile + strings.Repeat(" ", maxReplayMarksBytes-len(markedFile))))
	f.Add([]byte(markedFile + strings.Repeat(" ", maxReplayMarksBytes-len(markedFile)+1)))
	for _, seed := range realReplayMarksSeeds(f) {
		f.Add(seed)
	}

	f.Fuzz(func(t *testing.T, data []byte) {
		prevLog := slog.Default()
		slog.SetDefault(slog.New(slog.NewTextHandler(io.Discard, nil)))
		defer slog.SetDefault(prevLog)

		const startUnix = fuzzMarksStart
		// own is the cache's half-TTL: a 120 second window.
		const own = int64(120)

		// The oracle reads the bytes with the same decoder the loader uses and
		// applies the documented validity rules itself.
		var want replayMarksFile
		valid := len(data) <= maxReplayMarksBytes && json.Unmarshal(data, &want) == nil && want.Version == 1 && want.Window >= 1
		if valid {
			for id, ts := range want.Marks {
				if !ValidKeyID(id) || ts <= 0 {
					valid = false
					break
				}
			}
		}

		c1 := loadFuzzReplayMarks(t, data, startUnix)
		m := c1.marks
		if m == nil {
			t.Fatal("EnableReplayMarks installed no marks store")
		}
		if c1.started.Unix() != startUnix {
			t.Fatalf("started = %d, want %d", c1.started.Unix(), startUnix)
		}

		if !valid {
			if len(m.prior) != 0 {
				t.Fatalf("a rejected file left marks enforced: %v (file %q)", m.prior, data)
			}
			if m.window != own {
				t.Fatalf("a rejected file changed the window to %d (file %q)", m.window, data)
			}
		} else {
			wantWindow := max(own, want.Window)
			if m.window != wantWindow {
				t.Fatalf("window = %d, want %d (file %q)", m.window, wantWindow, data)
			}
			for id, ts := range want.Marks {
				// ts and startUnix are positive, so the difference cannot
				// overflow, which a startUnix+window sum could.
				retained := ts-startUnix <= wantWindow
				if !retained {
					if m.refuses(id, ts) {
						t.Fatalf("mark %d for %s is past the ceiling but was enforced (file %q)", ts, id, data)
					}
					continue
				}
				for _, probe := range []int64{ts, ts - 1, 1, 0, -ts, -1, math.MinInt64} {
					if !m.refuses(id, probe) {
						t.Fatalf("mark %d for %s does not refuse %d (window %d, file %q)", ts, id, probe, wantWindow, data)
					}
				}
				if ts < math.MaxInt64 && m.refuses(id, ts+1) {
					t.Fatalf("mark %d for %s refuses %d above it (file %q)", ts, id, ts+1, data)
				}
			}
		}

		for id := range m.prior {
			if !ValidKeyID(id) || m.prior[id] <= 0 {
				t.Fatalf("enforced mark %q=%d is malformed (file %q)", id, m.prior[id], data)
			}
		}
		for _, id := range []string{"ffffffffffffffff", "0000000000000000"} {
			if _, ok := m.prior[id]; !ok && m.refuses(id, math.MinInt64) {
				t.Fatalf("key %s has no mark but was refused (file %q)", id, data)
			}
		}

		c2 := loadFuzzReplayMarks(t, data, startUnix)
		if !reflect.DeepEqual(c1.marks.prior, c2.marks.prior) || c1.marks.window != c2.marks.window {
			t.Fatalf("loading is not deterministic: %v/%d then %v/%d (file %q)",
				c1.marks.prior, c1.marks.window, c2.marks.prior, c2.marks.window, data)
		}
	})
}

// loadFuzzReplayMarks writes data as the marks file in a fresh state directory
// and loads it into a cache started at startUnix.
func loadFuzzReplayMarks(t *testing.T, data []byte, startUnix int64) *NonceLRU {
	t.Helper()
	dir := t.TempDir()
	if data != nil {
		if err := os.WriteFile(filepath.Join(dir, ReplayMarksFileName), data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	c := NewNonceLRUStartedAt(100, 120, time.Unix(startUnix, 0))
	t.Cleanup(c.Close)
	if err := c.EnableReplayMarks(dir); err != nil {
		t.Fatalf("EnableReplayMarks on a writable directory: %v", err)
	}
	return c
}

// realReplayMarksSeeds returns marks files written by the real save paths: an
// exact flush and a padded synchronous write for a forward-dated request.
func realReplayMarksSeeds(f *testing.F) [][]byte {
	var seeds [][]byte
	now := time.Unix(fuzzMarksStart, 0)
	read := func(dir string) {
		if data, err := os.ReadFile(filepath.Join(dir, ReplayMarksFileName)); err == nil {
			seeds = append(seeds, data)
		}
	}

	dir := f.TempDir()
	c := NewNonceLRUStartedAt(100, 120, now.Add(-time.Minute))
	defer c.Close()
	if err := c.EnableReplayMarks(dir); err != nil {
		f.Fatal("EnableReplayMarks: ", err)
	}
	c.marks.record("0123456789abcdef", now.Unix()+30, now.Unix())
	read(dir)
	c.marks.record("fedcba9876543210", now.Unix()-5, now.Unix())
	c.marks.record("1111111111111111", now.Unix(), now.Unix())
	if err := c.FlushReplayMarks(); err != nil {
		f.Fatal("FlushReplayMarks: ", err)
	}
	read(dir)
	return seeds
}
