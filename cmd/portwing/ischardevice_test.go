// SPDX-License-Identifier: MIT

package main

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

func TestIsCharDevice(t *testing.T) {
	t.Parallel()

	t.Run("character device", func(t *testing.T) {
		t.Parallel()
		if runtime.GOOS == "windows" {
			t.Skip("no character device at os.DevNull on windows")
		}
		f, err := os.Open(os.DevNull)
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		if !isCharDevice(f) {
			t.Fatal("isCharDevice(/dev/null) = false, want true")
		}
	})

	t.Run("regular file", func(t *testing.T) {
		t.Parallel()
		f, err := os.Create(filepath.Join(t.TempDir(), "plain"))
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		if isCharDevice(f) {
			t.Fatal("isCharDevice(regular file) = true, want false")
		}
	})

	t.Run("pipe", func(t *testing.T) {
		t.Parallel()
		r, w, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		defer r.Close()
		defer w.Close()
		if isCharDevice(r) {
			t.Fatal("isCharDevice(pipe) = true, want false")
		}
	})

	t.Run("stat failure", func(t *testing.T) {
		t.Parallel()
		f, err := os.Create(filepath.Join(t.TempDir(), "closed"))
		if err != nil {
			t.Fatal(err)
		}
		if err := f.Close(); err != nil {
			t.Fatal(err)
		}
		if isCharDevice(f) {
			t.Fatal("isCharDevice(closed file) = true, want false")
		}
	})
}
