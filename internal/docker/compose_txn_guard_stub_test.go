// SPDX-License-Identifier: MIT

package docker

import "os"

// Most recovery tests build stacks of arbitrary files with no compose file in
// them, and only care what recovery does with the files. They run with a guard
// that accepts every stack, as recovery did before it checked the revision it
// would keep. The tests of that check (compose_txn_guard_test.go) install the
// real guard or their own.
func init() {
	recoveryGuard = func(*ComposeManager, string, *os.File) error { return nil }
}
