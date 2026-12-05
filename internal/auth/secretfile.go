// SPDX-License-Identifier: MIT

package auth

import (
	"fmt"
	"io"
	"os"
	"runtime"
)

// ReadSecretFile follows symlinks for mounted secrets and validates the opened
// file before reading it.
func ReadSecretFile(path, kind string, allowGroupRead bool) ([]byte, error) {
	// Reject known non-regular paths before opening them, which could block on a FIFO.
	info, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("%s %q is not a regular file (mode %s)", kind, path, info.Mode())
	}

	// #nosec G304 -- the path is explicit operator configuration.
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer func() { _ = file.Close() }()
	return readOpenedSecretFile(file, kind, allowGroupRead)
}

func readOpenedSecretFile(file *os.File, kind string, allowGroupRead bool) ([]byte, error) {
	path := file.Name()
	info, err := file.Stat()
	if err != nil {
		return nil, fmt.Errorf("checking the opened %s file: %w", kind, err)
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("%s %q is not a regular file (mode %s)", kind, path, info.Mode())
	}
	if err := validateCredentialPermissions(path, kind, info.Mode()); err != nil {
		return nil, err
	}
	if !allowGroupRead && runtime.GOOS != "windows" && info.Mode().Perm()&0o040 != 0 {
		return nil, fmt.Errorf("%s %q is group-readable (mode %04o): restrict permissions to 0600, or set ALLOW_GROUP_READABLE_SECRETS=true for a group-readable mount", kind, path, info.Mode().Perm())
	}
	return io.ReadAll(file)
}
