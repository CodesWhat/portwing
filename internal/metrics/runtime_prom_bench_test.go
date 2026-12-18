// SPDX-License-Identifier: MIT

package metrics

import (
	"context"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/codeswhat/portwing/internal/docker"
)

// benchMetricsClient serves n containers (every fourth one stopped) and a fixed
// stats sample, sleeping delay per stats call to stand in for the daemon.
type benchMetricsClient struct {
	n          int
	delay      time.Duration
	lists      atomic.Int64
	statsCalls atomic.Int64
}

func (c *benchMetricsClient) ListContainers(context.Context, bool) ([]docker.ContainerJSON, error) {
	c.lists.Add(1)
	out := make([]docker.ContainerJSON, c.n)
	for i := range out {
		state, status := "running", "Up 5 minutes (healthy)"
		if i%4 == 3 {
			state, status = "exited", "Exited (0) 2 hours ago"
		}
		out[i] = docker.ContainerJSON{
			ID:     fmt.Sprintf("%064x", i),
			Names:  []string{fmt.Sprintf("/service-%d", i)},
			Image:  "registry.example.com/team/service:1.2.3",
			State:  state,
			Status: status,
		}
	}
	return out, nil
}

func (c *benchMetricsClient) ContainerStats(ctx context.Context, _ string) (*docker.ContainerStatsResponse, error) {
	c.statsCalls.Add(1)
	if c.delay > 0 {
		select {
		case <-time.After(c.delay):
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	s := &docker.ContainerStatsResponse{}
	s.CPUStats.CPUUsage.TotalUsage = 123456789
	s.MemoryStats.Usage = 1 << 28
	s.MemoryStats.Limit = 1 << 30
	return s, nil
}

// BenchmarkWriteContainerPrometheus measures a whole container scrape with 500
// containers and no daemon latency, so the figure is Portwing's own cost:
// result build, label escaping and series formatting.
func BenchmarkWriteContainerPrometheus(b *testing.B) {
	for _, n := range []int{50, 500} {
		b.Run(fmt.Sprintf("containers_%d", n), func(b *testing.B) {
			col := NewContainerCollector(&benchMetricsClient{n: n})
			var out int
			b.ReportAllocs()
			for b.Loop() {
				var sb strings.Builder
				WriteContainerPrometheus(context.Background(), &sb, col, EscapeLabelValue)
				out = sb.Len()
			}
			b.ReportMetric(float64(out), "scrape-bytes")
		})
	}
}

// BenchmarkContainerScrapeConcurrent runs scrapes in parallel against a daemon
// that takes 1ms per stats call. The calls-per-scrape metric shows whether
// overlapping scrapes share one collection (below 1 per container) or each
// start their own.
func BenchmarkContainerScrapeConcurrent(b *testing.B) {
	client := &benchMetricsClient{n: 500, delay: time.Millisecond}
	col := NewContainerCollector(client)
	b.ReportAllocs()
	b.SetParallelism(4)
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			var sb strings.Builder
			WriteContainerPrometheus(context.Background(), &sb, col, EscapeLabelValue)
		}
	})
	b.ReportMetric(float64(client.statsCalls.Load())/float64(b.N), "stats-calls/scrape")
	b.ReportMetric(float64(client.lists.Load())/float64(b.N), "lists/scrape")
}

// BenchmarkEscapeLabelValue measures the escaper on the common clean value.
func BenchmarkEscapeLabelValue(b *testing.B) {
	b.Run("clean", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			_ = EscapeLabelValue("registry.example.com/team/service:1.2.3")
		}
	})
	b.Run("quoted", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			_ = EscapeLabelValue(`a"b\c` + "\n")
		}
	})
}
