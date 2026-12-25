// SPDX-License-Identifier: MIT

//go:build !linux && !darwin

package docker

// renameNoReplaceNative has no atomic no-replace rename here, so the caller
// checks the name and then renames.
func renameNoReplaceNative(int, string, int, string) (handled bool, err error) {
	return false, nil
}
