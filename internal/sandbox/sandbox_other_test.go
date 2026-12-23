// SPDX-License-Identifier: MIT

//go:build !linux

package sandbox

import (
	"errors"
	"testing"
)

func TestStubReportsUnavailable(t *testing.T) {
	if abi, ok := Probe(); ok || abi != 0 {
		t.Errorf("Probe() = (%d, %v), want (0, false)", abi, ok)
	}
	p := Policy{Read: []string{"/"}}
	if err := RestrictAndExec(p, "/bin/true", []string{"true"}, nil); !errors.Is(err, ErrUnavailable) {
		t.Errorf("RestrictAndExec error = %v, want ErrUnavailable", err)
	}
	called := false
	err := RestrictAndExecReport(p, "/bin/true", []string{"true"}, nil, func([]string) { called = true }, func() error { called = true; return nil })
	if !errors.Is(err, ErrUnavailable) || called {
		t.Errorf("RestrictAndExecReport = %v (callback called: %v), want ErrUnavailable and no callback", err, called)
	}
}
