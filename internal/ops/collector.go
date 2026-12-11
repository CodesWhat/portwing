// SPDX-License-Identifier: MIT

package ops

import (
	"sync"

	"github.com/codeswhat/portwing/internal/metrics"
)

// ContainerMetrics owns the one container collector every /metrics scrape
// shares. The zero value is ready to use.
type ContainerMetrics struct {
	once      sync.Once
	collector *metrics.ContainerCollector
}

// Get returns the collector, building it on the first call from whatever
// resolve returns. It is built lazily because tests inject their Docker client
// after the server or client is constructed. resolve runs at most once, and a
// nil result leaves the collector nil for good, which leaves the container
// series out of the scrape.
//
// A caller holding a typed pointer must return a literal nil for it: wrapped
// in the interface it would read as non-nil, and the collection runs on a
// goroutine of its own where the resulting nil dereference would take the
// agent down instead of failing the one scrape.
func (m *ContainerMetrics) Get(resolve func() metrics.DockerMetricsClient) *metrics.ContainerCollector {
	m.once.Do(func() {
		if client := resolve(); client != nil {
			m.collector = metrics.NewContainerCollector(client)
		}
	})
	return m.collector
}
