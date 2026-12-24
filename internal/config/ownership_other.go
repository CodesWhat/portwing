// SPDX-License-Identifier: MIT

//go:build !unix

package config

// lstatOwnership has no ownership to read here, so no Podman socket is trusted.
func lstatOwnership(string) (fileOwnership, bool) {
	return fileOwnership{}, false
}
