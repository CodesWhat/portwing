// SPDX-License-Identifier: MIT

package metrics

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/codeswhat/portwing/internal/docker"
)

const (
	diskUsageTTL     = time.Minute
	diskUsageTimeout = 2 * time.Minute
	diskScrapeWait   = 500 * time.Millisecond
)

type diskUsageClient interface {
	DiskReclaimable(context.Context) (docker.DiskReclaimableBytes, error)
}

// DiskUsageCollector shares a cached disk-usage sample across scrapes.
type DiskUsageCollector struct {
	client diskUsageClient

	mu        sync.Mutex
	flight    *diskUsageFlight
	result    docker.DiskReclaimableBytes
	expiresAt time.Time
}

type diskUsageFlight struct {
	done   chan struct{}
	result docker.DiskReclaimableBytes
}

func NewDiskUsageCollector(client diskUsageClient) *DiskUsageCollector {
	return &DiskUsageCollector{client: client}
}

func (c *DiskUsageCollector) collect(ctx context.Context) docker.DiskReclaimableBytes {
	if ctx.Err() != nil {
		return docker.DiskReclaimableBytes{}
	}
	c.mu.Lock()
	if time.Now().Before(c.expiresAt) {
		result := c.result
		c.mu.Unlock()
		return result
	}
	flight := c.flight
	if flight == nil {
		flight = &diskUsageFlight{done: make(chan struct{})}
		c.flight = flight

		// Keep the shared sample independent of individual scrape deadlines.
		// Its own deadline also applies when every scraper disconnects.
		go c.refresh(context.WithoutCancel(ctx), flight)
	}
	previous := c.result
	c.mu.Unlock()

	timer := time.NewTimer(diskScrapeWait)
	defer timer.Stop()
	select {
	case <-timer.C:
		return previous
	case <-ctx.Done():
		return docker.DiskReclaimableBytes{}
	case <-flight.done:
		return flight.result
	}
}

func (c *DiskUsageCollector) refresh(ctx context.Context, flight *diskUsageFlight) {
	ctx, cancel := context.WithTimeout(ctx, diskUsageTimeout)
	defer cancel()

	result, err := c.client.DiskReclaimable(ctx)
	if err != nil {
		slog.Debug("Docker disk usage metrics unavailable", "error", err)
		result = docker.DiskReclaimableBytes{}
	}

	c.mu.Lock()
	// Cache failures too, so a slow or unavailable daemon is never retried
	// at scrape frequency. A failed sample drops the previous values.
	c.result = result
	c.expiresAt = time.Now().Add(diskUsageTTL)
	c.flight = nil
	flight.result = result
	close(flight.done)
	c.mu.Unlock()
}

func (c *DiskUsageCollector) WritePrometheus(ctx context.Context, b *strings.Builder) {
	if c == nil {
		return
	}
	result := c.collect(ctx)
	samples := [...]struct {
		label string
		value *int64
	}{
		{"image", result.Images},
		{"container", result.Containers},
		{"volume", result.Volumes},
		{"build-cache", result.BuildCache},
	}
	const metric = "portwing_docker_disk_reclaimable_bytes"
	wroteHeader := false
	for _, sample := range samples {
		if sample.value == nil || *sample.value < 0 {
			continue
		}
		if !wroteHeader {
			fmt.Fprintf(b, "# HELP %s Docker disk space that can be reclaimed, in bytes.\n", metric)
			fmt.Fprintf(b, "# TYPE %s gauge\n", metric)
			wroteHeader = true
		}
		fmt.Fprintf(b, "%s{type=%q} %d\n", metric, sample.label, *sample.value)
	}
}
