// SPDX-License-Identifier: MIT

package auth

import (
	"fmt"
	"os"
	"runtime"
)

// SecretFilePermissionProblem reports why the file at path is a risky source for a
// secret, or "" when it is fine. It follows symlinks (Kubernetes and Docker
// mount secrets that way) and applies the same permission rules as the key
// files: no world-readable, no group- or world-writable. A group-readable file
// is also reported unless allowGroupRead is set, and a path that is not a
// regular file is always reported. A missing or unreadable path is not
// reported here: the caller's read surfaces that error.
func SecretFilePermissionProblem(path, kind string, allowGroupRead bool) string {
	info, err := os.Stat(path)
	if err != nil {
		return ""
	}
	if !info.Mode().IsRegular() {
		return fmt.Sprintf("%s %q is not a regular file (mode %s)", kind, path, info.Mode())
	}
	if err := validateCredentialPermissions(path, kind, info.Mode()); err != nil {
		return err.Error()
	}
	if !allowGroupRead && runtime.GOOS != "windows" && info.Mode().Perm()&0o040 != 0 {
		return fmt.Sprintf("%s %q is group-readable (mode %04o): restrict permissions to 0600", kind, path, info.Mode().Perm())
	}
	return ""
}
