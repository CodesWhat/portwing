// SPDX-License-Identifier: MIT

package metrics

func (c *ContainerCollector) ContainerWaiters() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.flight == nil {
		return 0
	}
	return c.flight.waiters
}
