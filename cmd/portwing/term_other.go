// SPDX-License-Identifier: MIT

//go:build !(linux || darwin || freebsd || netbsd || openbsd)

package main

import (
	"io"
	"os"
)

// readSecretLine refuses terminal input: without a way to turn echo off here,
// the credential would be printed as it's typed.
func readSecretLine(_ *os.File, _ io.Writer, _ string) (string, error) {
	return "", errTerminalInput
}
