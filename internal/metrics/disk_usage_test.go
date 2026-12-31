// SPDX-License-Identifier: MIT

package metrics

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/codeswhat/portwing/internal/docker"
)

type diskUsageClientFunc func(context.Context) (docker.DiskReclaimableBytes, error)

func (f diskUsageClientFunc) DiskReclaimable(ctx context.Context) (docker.DiskReclaimableBytes, error) {
	return f(ctx)
}

func scrapeDiskUsage(ctx context.Context, collector *DiskUsageCollector) string {
	var b strings.Builder
	collector.WritePrometheus(ctx, &b)
	return b.String()
}

func TestDisabledDiskUsageCollectorOmitsMetrics(t *testing.T) {
	t.Parallel()
	if body := scrapeDiskUsage(t.Context(), nil); body != "" {
		t.Fatalf("disabled collector emitted metrics:\n%s", body)
	}
}

func TestDiskUsageCollectorSharesAndRefreshesCache(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		var calls atomic.Int32
		release := make(chan struct{})
		collector := NewDiskUsageCollector(diskUsageClientFunc(func(ctx context.Context) (docker.DiskReclaimableBytes, error) {
			call := calls.Add(1)
			select {
			case <-release:
			case <-ctx.Done():
				return docker.DiskReclaimableBytes{}, ctx.Err()
			}
			return docker.DiskReclaimableBytes{
				Images:     new(int64(call)),
				Containers: new(int64(0)),
				Volumes:    new(int64(-1)),
			}, nil
		}))

		const scrapers = 12
		results := make(chan string, scrapers)
		for range scrapers {
			go func() { results <- scrapeDiskUsage(t.Context(), collector) }()
		}

		synctest.Wait()
		close(release)
		for range scrapers {
			body := <-results
			if !strings.Contains(body, "# TYPE portwing_docker_disk_reclaimable_bytes gauge\n") ||
				!strings.Contains(body, "portwing_docker_disk_reclaimable_bytes{type=\"image\"} 1\n") ||
				!strings.Contains(body, "portwing_docker_disk_reclaimable_bytes{type=\"container\"} 0\n") ||
				strings.Contains(body, "type=\"volume\"") || strings.Contains(body, "type=\"build-cache\"") {
				t.Errorf("unexpected scrape body:\n%s", body)
			}
		}
		time.Sleep(59 * time.Second)
		if body := scrapeDiskUsage(t.Context(), collector); !strings.Contains(body, "{type=\"image\"} 1\n") || calls.Load() != 1 {
			t.Fatalf("after 59s, calls = %d, body:\n%s", calls.Load(), body)
		}

		time.Sleep(time.Second)
		if body := scrapeDiskUsage(t.Context(), collector); !strings.Contains(body, "{type=\"image\"} 2\n") || calls.Load() != 2 {
			t.Fatalf("after 60s, calls = %d, body:\n%s", calls.Load(), body)
		}
	})
}

func TestDiskUsageCollectorDropsStaleValuesAndCachesFailure(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		var calls atomic.Int32
		collector := NewDiskUsageCollector(diskUsageClientFunc(func(context.Context) (docker.DiskReclaimableBytes, error) {
			if calls.Add(1) == 2 {
				return docker.DiskReclaimableBytes{}, errors.New("daemon unavailable")
			}
			return docker.DiskReclaimableBytes{BuildCache: new(int64(35))}, nil
		}))

		if body := scrapeDiskUsage(t.Context(), collector); !strings.Contains(body, "{type=\"build-cache\"} 35\n") {
			t.Fatalf("unexpected initial scrape:\n%s", body)
		}
		time.Sleep(time.Minute)
		if body := scrapeDiskUsage(t.Context(), collector); body != "" {
			t.Fatalf("failed refresh retained stale values:\n%s", body)
		}
		time.Sleep(59 * time.Second)
		if body := scrapeDiskUsage(t.Context(), collector); body != "" || calls.Load() != 2 {
			t.Fatalf("failure should be cached, calls = %d, body:\n%s", calls.Load(), body)
		}
		time.Sleep(time.Second)
		if body := scrapeDiskUsage(t.Context(), collector); !strings.Contains(body, "{type=\"build-cache\"} 35\n") || calls.Load() != 3 {
			t.Fatalf("expected recovery, calls = %d, body:\n%s", calls.Load(), body)
		}
	})
}

func TestDiskUsageCollectorBoundsWorkAndHonorsScrapeCancellation(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		var calls atomic.Int32
		collector := NewDiskUsageCollector(diskUsageClientFunc(func(ctx context.Context) (docker.DiskReclaimableBytes, error) {
			calls.Add(1)
			<-ctx.Done()
			return docker.DiskReclaimableBytes{}, ctx.Err()
		}))

		scrape, cancel := context.WithCancel(t.Context())
		cancel()
		if body := scrapeDiskUsage(scrape, collector); body != "" || calls.Load() != 0 {
			t.Fatalf("already cancelled scrape caused a disk usage request")
		}

		scrape, cancel = context.WithTimeout(t.Context(), 100*time.Millisecond)
		defer cancel()
		start := time.Now()
		if body := scrapeDiskUsage(scrape, collector); body != "" || time.Since(start) != 100*time.Millisecond {
			t.Fatalf("scrape should have exited on its own deadline")
		}

		if body := scrapeDiskUsage(t.Context(), collector); body != "" || time.Since(start) != 100*time.Millisecond+diskScrapeWait || calls.Load() != 1 {
			t.Fatalf("scrape should stop waiting for the shared request, calls = %d, elapsed = %v", calls.Load(), time.Since(start))
		}
		time.Sleep(diskUsageTimeout)
		synctest.Wait()
		if body := scrapeDiskUsage(t.Context(), collector); body != "" || calls.Load() != 1 {
			t.Fatal("deadline failure was not cached")
		}
	})
}

func TestDiskUsageSlowDaemon(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var calls atomic.Int32
		collector := NewDiskUsageCollector(diskUsageClientFunc(func(ctx context.Context) (docker.DiskReclaimableBytes, error) {
			n := calls.Add(1)
			select {
			case <-ctx.Done():
				return docker.DiskReclaimableBytes{}, ctx.Err()
			case <-time.After(65 * time.Second):
				return docker.DiskReclaimableBytes{Images: new(int64(n))}, nil
			}
		}))
		if got := scrapeDiskUsage(t.Context(), collector); got != "" {
			t.Fatalf("cold scrape: %s", got)
		}
		time.Sleep(65 * time.Second)
		if got := scrapeDiskUsage(t.Context(), collector); !strings.Contains(got, `{type="image"} 1`) {
			t.Fatalf("first sample: %s", got)
		}
		time.Sleep(time.Minute)
		if got := scrapeDiskUsage(t.Context(), collector); !strings.Contains(got, `{type="image"} 1`) {
			t.Fatalf("in-flight refresh: %s", got)
		}
		time.Sleep(65 * time.Second)
		if got := scrapeDiskUsage(t.Context(), collector); !strings.Contains(got, `{type="image"} 2`) || calls.Load() != 2 {
			t.Fatalf("second sample: %s", got)
		}
	})
}
