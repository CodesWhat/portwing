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

// execDisabled reports whether DISABLE_EXEC is set.
func (c *Client) execDisabled() bool { return c.cfg != nil && c.cfg.DisableExec }

// composeDisabled reports whether DISABLE_COMPOSE is set.
func (c *Client) composeDisabled() bool { return c.cfg != nil && c.cfg.DisableCompose }

// isExecRequestPath reports whether a request path, with its query dropped and
// percent-decoded as the daemon routes it, is one of the exec or attach routes
// DISABLE_EXEC refuses.
func isExecRequestPath(path string) bool {
	pathOnly, _, _ := strings.Cut(path, "?")
	if decoded, err := url.PathUnescape(pathOnly); err == nil {
		pathOnly = decoded
	}
	return docker.IsExecRoute(pathOnly)
}

// disabledCapabilityFor names the switched-off capability a request path
// needs, or "" when the path is allowed. readPump runs it before a request
// takes a handler slot or registers a streamed body, so a refused upload
// reserves nothing; handleRequestTo repeats the same checks.
func (c *Client) disabledCapabilityFor(path string) string {
	composePath, _, _ := strings.Cut(path, "?")
	switch {
	case composePath == composeRequestPrefix && c.composeDisabled():
		return protocol.CapCompose
	case c.execDisabled() && isExecRequestPath(path):
		return protocol.CapExec
	}
	return ""
}

func capabilityDisabledMessage(capability string) string {
	return capability + " is disabled on this agent"
}

// refuseDisabledRequest answers a request message for a switched-off
// capability with an error frame and audits it with the capability_disabled
// reason: compose as a compose_op, an exec start as an exec_start, any other
// exec or attach route as a denied api_request.
func (c *Client) refuseDisabledRequest(req protocol.RequestMessage, target outboundTarget, capability string) {
	slog.Warn("request refused: capability disabled", "capability", capability)
	actor := c.redactedControllerURL()
	reason := audit.WithReason(audit.ReasonCapabilityDisabled)
	switch capability {
	case protocol.CapCompose:
		c.auditor.ComposeOp(actor, "", "", audit.OutcomeDenied, target.auditKeyID(), reason)
	default:
		if id, routePath, ok := rawExecStart(req.Method, req.Path); ok {
			c.auditor.ExecStart(actor, routePath, id, audit.OutcomeDenied, target.auditKeyID(), reason)
		} else {
			c.auditor.APIRequest(actor, req.Method, auditPath(req.Path), audit.OutcomeDenied, 403, 0, target.auditKeyID(), reason)
		}
	}
	_ = c.sendTypedMessageTo(target, protocol.TypeError, protocol.ErrorMessage{
		Message:   capabilityDisabledMessage(capability),
		Code:      protocol.ErrorCodeCapabilityDisabled,
		RequestID: req.RequestID,
	})
}

// refuseDisabledExecStart refuses a typed exec_start under DISABLE_EXEC: it
// audits the attempt, sends the error frame, then an exec_end so a controller
// waiting on exec_ready is released. No session is registered.
func (c *Client) refuseDisabledExecStart(target outboundTarget, msg protocol.ExecStartMessage) {
	slog.Warn("exec_start refused: capability disabled", "capability", protocol.CapExec)
	c.auditor.ExecStart(c.redactedControllerURL(), msg.ContainerID, msg.ExecID, audit.OutcomeDenied, c.auditKeyID(), audit.WithReason(audit.ReasonCapabilityDisabled))
	_ = c.sendTypedMessageTo(target, protocol.TypeError, protocol.ErrorMessage{
		Message:   capabilityDisabledMessage(protocol.CapExec),
		Code:      protocol.ErrorCodeCapabilityDisabled,
		RequestID: msg.ExecID,
	})
	_ = c.sendTypedMessageTo(target, protocol.TypeExecEnd, protocol.ExecEndMessage{
		ExecID: msg.ExecID,
		Reason: capabilityDisabledMessage(protocol.CapExec),
	})
}
