// SPDX-License-Identifier: MIT

package main

import (
	"bytes"
	"log/slog"
	"strings"
	"sync"
	"testing"

	"github.com/codeswhat/portwing/internal/config"
)

// syncBuffer is a bytes.Buffer safe to write from the slog handler while the
// test reads it, so a stray logger elsewhere in the process can't race it.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func TestLogDisabledCapabilities(t *testing.T) {
	for _, tc := range []struct {
		name string
		cfg  config.Config
		want string
	}{
		{"none", config.Config{}, ""},
		{"exec", config.Config{DisableExec: true}, "disabled=exec"},
		{"both", config.Config{DisableExec: true, DisableCompose: true}, "disabled=exec,compose"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var buf syncBuffer
			prev := slog.Default()
			slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
			t.Cleanup(func() { slog.SetDefault(prev) })

			logDisabledCapabilities(&tc.cfg)

			got := buf.String()
			if tc.want == "" {
				if got != "" {
					t.Fatalf("logged %q, want nothing", got)
				}
				return
			}
			if !strings.Contains(got, "level=INFO") || !strings.Contains(got, tc.want) {
				t.Fatalf("log = %q, want an INFO line with %q", got, tc.want)
			}
		})
	}
}
