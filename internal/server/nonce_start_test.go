// SPDX-License-Identifier: MIT

package server

import "time"

// The tests in this package sign requests with the present time and send them
// to a server built a moment earlier, and some back-date them. The nonce cache's
// startup floor refuses timestamps older than the start, so the tests build
// their server without a floor. The floor is tested in internal/auth.
func init() {
	nonceCacheStart = func() time.Time { return time.Time{} }
}
