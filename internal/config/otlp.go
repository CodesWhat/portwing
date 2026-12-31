// SPDX-License-Identifier: MIT

package config

import (
	"errors"
	"net/url"
	"strings"
)

func loadOTLPMetricsEndpoint() (string, error) {
	raw := getEnv("PORTWING_OTLP_METRICS_ENDPOINT", "")
	if raw == "" {
		return "", nil
	}
	endpoint, err := url.Parse(raw)
	if err != nil || endpoint.Scheme != "https" || endpoint.Hostname() == "" ||
		endpoint.User != nil || endpoint.ForceQuery || endpoint.RawQuery != "" || strings.Contains(raw, "#") {
		return "", errors.New("PORTWING_OTLP_METRICS_ENDPOINT must be an HTTPS URL without credentials, a query or a fragment")
	}
	if endpoint.Path == "" || endpoint.Path == "/" {
		endpoint.Path = "/v1/metrics"
		endpoint.RawPath = ""
	}
	return endpoint.String(), nil
}
