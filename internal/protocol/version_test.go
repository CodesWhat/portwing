// SPDX-License-Identifier: MIT

package protocol

// Releases override AgentVersion with -ldflags -X, which silently does nothing
// to a const. Taking its address stops compiling if it ever becomes one.
var _ *string = &AgentVersion
