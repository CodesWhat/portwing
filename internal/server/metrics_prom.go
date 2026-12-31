// SPDX-License-Identifier: MIT

package server

import (
	"io"
	"net/http"
	"strings"

	"github.com/codeswhat/portwing/internal/metrics"
	"github.com/codeswhat/portwing/internal/protocol"
)

// handleMetrics emits host and per-container metrics in Prometheus text
// exposition format (version 0.0.4). It is registered at both
// GET /_portwing/metrics and GET /metrics.
func (s *Server) handleMetrics(w http.ResponseWriter, r *http.Request) {
	var b strings.Builder

	metrics.WriteProcessPrometheus(&b, protocol.AgentVersion, s.startTime)
	metrics.WriteHostPrometheus(&b, s.collector)
	metrics.WriteContainerPrometheus(r.Context(), &b, s.containerCollector(), metrics.EscapeLabelValue)

	s.diskMetrics.WritePrometheus(r.Context(), &b)

	if s.metrics != nil {
		if s.auditor != nil {
			s.setAuditMetrics(s.auditor.Stats())
		}
		s.metrics.WritePrometheus(&b, metrics.EscapeLabelValue)
	}

	w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_, _ = io.WriteString(w, b.String())
}

// containerCollector returns the process-wide container collector, building it
// on first use so a Server assembled directly in a test shares one too. Every
// scrape must go through the same collector: that is what keeps concurrent
// scrapes down to a single Docker stats pool.
func (s *Server) containerCollector() *metrics.ContainerCollector {
	return s.containerMetrics.Get(func() metrics.DockerMetricsClient {
		// A nil client has to be dropped here, while it is still a typed
		// pointer: see ops.ContainerMetrics.Get.
		if s.dockerClient == nil {
			return nil
		}
		return s.dockerClient
	})
}
