// SPDX-License-Identifier: MIT

package main

import (
	"bytes"
	"log/slog"
	"strings"
	"testing"

	"github.com/codeswhat/portwing/internal/config"
)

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
			var buf bytes.Buffer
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
