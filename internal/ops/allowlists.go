// SPDX-License-Identifier: MIT

package ops

import (
	"fmt"
	"log/slog"

	"github.com/codeswhat/portwing/internal/config"
)

// Allowlists are the parsed ALLOWED_CIDRS, ALLOWED_ORIGINS and ALLOWED_HOSTS
// values the admission guard checks.
type Allowlists struct {
	Sources *config.SourceAllowlist
	Origins *config.OriginAllowlist
	Hosts   *config.HostAllowlist
}

// ParseAllowlists parses all three lists from cfg and fails on the first bad
// one. The Standard server uses it: config.Load has validated the values, so
// an error here means a hand-built config and startup should stop.
func ParseAllowlists(cfg *config.Config) (Allowlists, error) {
	sources, err := config.ParseSourceAllowlist(cfg.AllowedCIDRs)
	if err != nil {
		return Allowlists{}, fmt.Errorf("parsing ALLOWED_CIDRS: %w", err)
	}
	origins, err := config.ParseOriginAllowlist(cfg.AllowedOrigins)
	if err != nil {
		return Allowlists{}, fmt.Errorf("parsing ALLOWED_ORIGINS: %w", err)
	}
	hosts, err := config.ParseHostAllowlist(cfg.AllowedHosts)
	if err != nil {
		return Allowlists{}, fmt.Errorf("parsing ALLOWED_HOSTS: %w", err)
	}
	return Allowlists{Sources: sources, Origins: origins, Hosts: hosts}, nil
}

// ParseListenerAllowlists parses the Origin and Host lists for the edge
// operations listener, which has no source restriction. A parse failure can
// only come from a hand-built config; each list falls back to its empty value,
// which rejects every Origin and admits only the built-in hosts.
func ParseListenerAllowlists(cfg *config.Config) Allowlists {
	origins, err := config.ParseOriginAllowlist(cfg.AllowedOrigins)
	if err != nil {
		slog.Error("invalid ALLOWED_ORIGINS, allowing no origins", "error", err)
		origins = &config.OriginAllowlist{}
	}
	hosts, err := config.ParseHostAllowlist(cfg.AllowedHosts)
	if err != nil {
		slog.Error("invalid ALLOWED_HOSTS, allowing only built-in hosts", "error", err)
		hosts = &config.HostAllowlist{}
	}
	return Allowlists{Origins: origins, Hosts: hosts}
}
