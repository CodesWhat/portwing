// SPDX-License-Identifier: MIT

package edge

import (
	"log/slog"
	"net/url"
	"strings"

	"github.com/codeswhat/portwing/internal/audit"
	"github.com/codeswhat/portwing/internal/docker"
	"github.com/codeswhat/portwing/internal/protocol"
)

// isLibpodRequestPath reports whether a request path, with its query dropped
// and percent-decoded as the daemon routes it, addresses Podman's native
// libpod API.
func isLibpodRequestPath(path string) bool {
	pathOnly, _, _ := strings.Cut(path, "?")
	if decoded, err := url.PathUnescape(pathOnly); err == nil {
		pathOnly = decoded
	}
	return docker.IsLibpodRoute(pathOnly)
}

// refuseUnsupportedRequest answers a request for an API Portwing doesn't
// serve with an unsupported_api error frame and audits it as a denied
// api_request with the unsupported_api reason.
func (c *Client) refuseUnsupportedRequest(req protocol.RequestMessage, target outboundTarget) {
	slog.Warn("request refused: unsupported API", "code", protocol.ErrorCodeUnsupportedAPI)
	c.auditor.APIRequest(c.redactedControllerURL(), req.Method, auditPath(req.Path), audit.OutcomeDenied, 403, 0, target.auditKeyID(), audit.WithReason(audit.ReasonUnsupportedAPI))
	_ = c.sendTypedMessageTo(target, protocol.TypeError, protocol.ErrorMessage{
		Message:   "the libpod API is not served; only the Docker-compatible API is available",
		Code:      protocol.ErrorCodeUnsupportedAPI,
		RequestID: req.RequestID,
	})
}
