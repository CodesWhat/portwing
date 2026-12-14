// SPDX-License-Identifier: MIT

package protocol

import "slices"

// Capability names the DISABLE_EXEC and DISABLE_COMPOSE switches remove from
// every advertised list.
const (
	CapExec    = "exec"
	CapCompose = "compose"
)

// CapEventReplay is advertised by the Drydock adapter once container events
// carry timeNano and dedupeKey and are replayed after a controller or Docker
// socket gap. Drydock gates its replay consumer on it. It is not switchable.
const CapEventReplay = "event-replay"

// ErrorCodeCapabilityDisabled is the code on an edge error frame, and the
// "code" field of a Standard 403 body, for a request refused because the
// operator disabled that capability.
const ErrorCodeCapabilityDisabled = "capability_disabled"

// ErrorCodeUnsupportedAPI is the "code" field of the 403 body for a proxied
// request to an API Portwing doesn't serve, such as Podman's native libpod API.
const ErrorCodeUnsupportedAPI = "unsupported_api"

// ErrorCodeRoleForbidden is the code on the 403 a Standard-mode request gets
// when the Ed25519 key that signed it has a role that doesn't allow the route.
const ErrorCodeRoleForbidden = "role_forbidden"

// WithoutCapabilities returns capabilities minus every name in drop, keeping
// order and leaving the input slice unchanged.
func WithoutCapabilities(capabilities []string, drop ...string) []string {
	if len(drop) == 0 {
		return capabilities
	}
	out := make([]string, 0, len(capabilities))
	for _, c := range capabilities {
		if !slices.Contains(drop, c) {
			out = append(out, c)
		}
	}
	return out
}

// MergeCapabilities preserves the first occurrence of each case-sensitive
// capability across the supplied groups, without changing the input slices.
func MergeCapabilities(groups ...[]string) []string {
	var merged []string
	seen := make(map[string]struct{})
	for _, group := range groups {
		for _, capability := range group {
			if _, exists := seen[capability]; exists {
				continue
			}
			seen[capability] = struct{}{}
			merged = append(merged, capability)
		}
	}
	return merged
}

// StandardCapabilities returns the capabilities every Standard-mode agent
// advertises regardless of adapter. /_portwing/info and the Drydock dd:ack
// event both build their list from it plus the adapter's own capabilities, so
// the two never disagree.
func StandardCapabilities() []string {
	return []string{CapCompose, CapExec, "metrics", "events", CapRequestTimeout}
}
