// SPDX-License-Identifier: MIT

package metrics

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/codeswhat/portwing/internal/docker"
)

// An observation equal to a bucket's upper bound belongs in that bucket: le is
// "less than or equal". Each bound is observed on its own registry, so the
// bucket at the bound holds 1 and the one below it holds 0.
func TestObserveRequestDurationCountsValueEqualToBound(t *testing.T) {
	t.Parallel()
	for i, bound := range histogramBuckets {
		t.Run(fmt.Sprint(bound), func(t *testing.T) {
			t.Parallel()
			reg := NewRegistry()
			reg.ObserveRequestDuration(bound)
			var b strings.Builder
			reg.WritePrometheus(&b, EscapeLabelValue)
			out := b.String()
			// Compare whole lines: a substring ending in 1 also matches 10.
			lines := strings.Split(out, "\n")
			at := fmt.Sprintf(`portwing_http_request_duration_seconds_bucket{le="%g"} 1`, bound)
			if !slices.Contains(lines, at) {
				t.Fatalf("observing %g: missing line %q in:\n%s", bound, at, out)
			}
			if i > 0 {
				below := fmt.Sprintf(`portwing_http_request_duration_seconds_bucket{le="%g"} 0`, histogramBuckets[i-1])
				if !slices.Contains(lines, below) {
					t.Fatalf("observing %g: missing line %q in:\n%s", bound, below, out)
				}
			}
		})
	}
}

// Free memory exactly equal to total leaves nothing used; free above total
// clamps to zero instead of wrapping the unsigned subtraction.
func TestCollectMemoryUsedClampsAtZero(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name      string
		free      string
		wantUsed  uint64
		wantTotal uint64
	}{
		{"free equals total", "1000", 0, 1000 * 1024},
		{"free above total", "2000", 0, 1000 * 1024},
		{"free one kB below total", "999", 1024, 1000 * 1024},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			mkProcFixture(t, dir, "meminfo", "MemTotal: 1000 kB\nMemAvailable: "+tt.free+" kB\n")
			m := &HostMetrics{}
			collectorWithProc(dir).collectMemory(m)
			if m.MemoryTotal != tt.wantTotal || m.MemoryUsed != tt.wantUsed {
				t.Fatalf("total=%d used=%d, want total=%d used=%d", m.MemoryTotal, m.MemoryUsed, tt.wantTotal, tt.wantUsed)
			}
		})
	}
}

// blocks*size is exact up to the largest block count that does not overflow.
// One more block saturates. Pinning the exact product at the limit separates
// the saturating branch from the multiplication.
func TestStatfsBytesSaturatesOnlyPastTheLimit(t *testing.T) {
	t.Parallel()
	const size = 4096
	limit := uint64(math.MaxUint64 / size)
	if got, want := statfsBytes(limit, size), limit*size; got != want {
		t.Fatalf("statfsBytes(limit) = %d, want %d", got, want)
	}
	if got := statfsBytes(limit+1, size); got != math.MaxUint64 {
		t.Fatalf("statfsBytes(limit+1) = %d, want saturation at MaxUint64", got)
	}
}

// The first two lines of /proc/net/dev are headers and are skipped by
// position, not by shape. Here both look like interface rows, so only the
// skip keeps their bytes out of the total.
func TestCollectNetworkSkipsFirstTwoLinesByPosition(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	mkProcFixture(t, dir, filepath.Join("net", "dev"),
		"  eth8: 1000 0 0 0 0 0 0 0 1000 0\n"+
			"  eth9: 2000 0 0 0 0 0 0 0 2000 0\n"+
			"  eth0: 7 0 0 0 0 0 0 0 9 0\n")
	m := &HostMetrics{}
	collectorWithProc(dir).collectNetwork(m)
	if m.NetworkRxBytes != 7 || m.NetworkTxBytes != 9 {
		t.Fatalf("rx=%d tx=%d, want rx=7 tx=9 (header lines skipped)", m.NetworkRxBytes, m.NetworkTxBytes)
	}
}

// A row needs fields[8] (tx_bytes), so exactly nine fields is enough.
func TestCollectNetworkAcceptsExactlyNineFields(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	mkProcFixture(t, dir, filepath.Join("net", "dev"),
		netDevHeader+
			"  eth0: 10 0 0 0 0 0 0 0 20\n"+
			"  eth1: 5 0 0 0 0 0 0 7\n")
	m := &HostMetrics{}
	collectorWithProc(dir).collectNetwork(m)
	if m.NetworkRxBytes != 10 || m.NetworkTxBytes != 20 {
		t.Fatalf("rx=%d tx=%d, want rx=10 tx=20 (nine-field row counted, eight-field row dropped)", m.NetworkRxBytes, m.NetworkTxBytes)
	}
}

// The data root lookup distinguishes a failed call from an answered one, and
// an answer without a path from an answer with one.
func TestDataRootBranches(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	for _, tt := range []struct {
		name      string
		fake      *fakeDockerInfo
		wantRoot  string
		wantKnown bool
	}{
		{"error keeps default and stays unknown", &fakeDockerInfo{err: context.DeadlineExceeded}, defaultDockerDataRoot, false},
		{"nil info is final", &fakeDockerInfo{}, defaultDockerDataRoot, true},
		{"empty root is final", &fakeDockerInfo{info: &docker.DockerInfo{}}, defaultDockerDataRoot, true},
		{"real root is adopted", &fakeDockerInfo{info: &docker.DockerInfo{DockerRootDir: root}}, root, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			c := NewDaemonCollector(tt.fake, false)
			if got := c.dataRoot(); got != tt.wantRoot {
				t.Fatalf("dataRoot() = %q, want %q", got, tt.wantRoot)
			}
			if c.dataRootKnown != tt.wantKnown {
				t.Fatalf("dataRootKnown = %v, want %v", c.dataRootKnown, tt.wantKnown)
			}
		})
	}
}

// run publishes its results and clears the flight only when the flight is
// still the collector's current one.
func TestRunClearsOnlyItsOwnFlight(t *testing.T) {
	t.Parallel()
	newCollector := func() *ContainerCollector {
		return NewContainerCollector(&emptyMetricsClient{})
	}

	t.Run("current flight is cleared", func(t *testing.T) {
		t.Parallel()
		c := newCollector()
		flight := &containerFlight{done: make(chan struct{}), waiters: 2}
		c.flight = flight
		c.run(context.Background(), flight)
		if c.flight != nil {
			t.Fatal("run left a finished flight in place; the next scrape would reuse stale results")
		}
		select {
		case <-flight.done:
		default:
			t.Fatal("run did not close done")
		}
	})

	t.Run("newer flight is left alone", func(t *testing.T) {
		t.Parallel()
		c := newCollector()
		old := &containerFlight{done: make(chan struct{}), waiters: 1}
		newer := &containerFlight{done: make(chan struct{}), waiters: 1}
		c.flight = newer
		c.run(context.Background(), old)
		if c.flight != newer {
			t.Fatal("run cleared a flight it does not own")
		}
	})
}

// leave cancels the collection and clears the flight when the last waiter goes,
// and does neither while another scrape is still waiting. A flight that is no
// longer current is never cleared.
func TestLeaveReleasesFlightOnLastWaiter(t *testing.T) {
	t.Parallel()
	newFlight := func(waiters int, cancelled *atomic.Bool) *containerFlight {
		return &containerFlight{
			done:    make(chan struct{}),
			waiters: waiters,
			cancel:  func() { cancelled.Store(true) },
		}
	}

	t.Run("last waiter clears and cancels", func(t *testing.T) {
		t.Parallel()
		var cancelled atomic.Bool
		c := NewContainerCollector(&emptyMetricsClient{})
		flight := newFlight(1, &cancelled)
		c.flight = flight
		c.leave(flight)
		if c.flight != nil {
			t.Fatal("flight still current after its last waiter left")
		}
		if !cancelled.Load() {
			t.Fatal("collection was not cancelled when the last waiter left")
		}
	})

	t.Run("earlier waiter changes nothing", func(t *testing.T) {
		t.Parallel()
		var cancelled atomic.Bool
		c := NewContainerCollector(&emptyMetricsClient{})
		flight := newFlight(2, &cancelled)
		c.flight = flight
		c.leave(flight)
		if c.flight != flight {
			t.Fatal("flight was cleared while a waiter remained")
		}
		if cancelled.Load() {
			t.Fatal("collection was cancelled while a waiter remained")
		}
		if flight.waiters != 1 {
			t.Fatalf("waiters = %d, want 1", flight.waiters)
		}
	})

	t.Run("last waiter of a replaced flight leaves the new one", func(t *testing.T) {
		t.Parallel()
		var cancelled atomic.Bool
		c := NewContainerCollector(&emptyMetricsClient{})
		old := newFlight(1, &cancelled)
		newer := newFlight(1, new(atomic.Bool))
		c.flight = newer
		c.leave(old)
		if c.flight != newer {
			t.Fatal("leave cleared a flight it does not own")
		}
		if !cancelled.Load() {
			t.Fatal("the abandoned collection was not cancelled")
		}
	})
}

// A container's cpu figure is TotalUsage in nanoseconds converted to seconds.
func TestCollectContainersReportsCPUSeconds(t *testing.T) {
	t.Parallel()
	var stats docker.ContainerStatsResponse
	if err := json.Unmarshal([]byte(`{"cpu_stats":{"cpu_usage":{"total_usage":2500000000}}}`), &stats); err != nil {
		t.Fatal(err)
	}
	client := &oneContainerClient{stats: &stats}
	got := collectContainers(context.Background(), client)
	if len(got) != 1 {
		t.Fatalf("collected %d containers, want 1", len(got))
	}
	if got[0].cpu != 2.5 {
		t.Fatalf("cpu = %v, want 2.5 seconds", got[0].cpu)
	}
}

// A stats failure drops that container and nothing else: the worker keeps
// taking jobs. With more containers than workers, one worker quitting on its
// first failure would leave the producer blocked with nobody to receive.
type failingStatsClient struct {
	containers int
	okID       string
}

func (c *failingStatsClient) ListContainers(context.Context, bool) ([]docker.ContainerJSON, error) {
	out := make([]docker.ContainerJSON, c.containers)
	for i := range out {
		out[i] = docker.ContainerJSON{ID: fmt.Sprintf("c%d", i), Image: "img"}
	}
	return out, nil
}

func (c *failingStatsClient) ContainerStats(_ context.Context, id string) (*docker.ContainerStatsResponse, error) {
	if id != c.okID {
		return nil, errors.New("stats unavailable")
	}
	return &docker.ContainerStatsResponse{}, nil
}

func TestCollectContainersSurvivesStatsFailures(t *testing.T) {
	t.Parallel()
	const containers = 20 // more than the eight workers
	client := &failingStatsClient{containers: containers, okID: fmt.Sprintf("c%d", containers-1)}
	done := make(chan []containerResult, 1)
	go func() { done <- collectContainers(context.Background(), client) }()
	select {
	case got := <-done:
		// Every listed container is kept for its state series; only the one
		// whose stats call succeeded carries resource figures.
		if len(got) != containers {
			t.Fatalf("collected %d containers, want %d", len(got), containers)
		}
		for _, result := range got {
			if result.hasStats != (result.id == client.okID) {
				t.Fatalf("container %s hasStats = %v, want only %s", result.id, result.hasStats, client.okID)
			}
		}
	case <-time.After(10 * time.Second):
		t.Fatal("collectContainers stalled after stats failures")
	}
}

type emptyMetricsClient struct{}

func (*emptyMetricsClient) ListContainers(context.Context, bool) ([]docker.ContainerJSON, error) {
	return nil, nil
}

func (*emptyMetricsClient) ContainerStats(context.Context, string) (*docker.ContainerStatsResponse, error) {
	return &docker.ContainerStatsResponse{}, nil
}

type oneContainerClient struct {
	stats *docker.ContainerStatsResponse
}

func (*oneContainerClient) ListContainers(context.Context, bool) ([]docker.ContainerJSON, error) {
	return []docker.ContainerJSON{{ID: "c1", Names: []string{"/one"}, Image: "img"}}, nil
}

func (c *oneContainerClient) ContainerStats(context.Context, string) (*docker.ContainerStatsResponse, error) {
	return c.stats, nil
}

// A container scrape reserves its output size up front: 64 bytes of headroom
// per container label set, times every series group and a fixed 2 KiB of
// headers. A mis-sized reservation still renders the same text but regrows the
// builder, which lands on a different capacity than a single Grow does. A few
// container counts are tried because one regrow can land on the same capacity
// as the reservation by chance.
func TestWriteContainerPrometheusReservesOutputOnce(t *testing.T) {
	t.Parallel()

	for _, containers := range []int{1, 2, 3, 5, 8, 13, 40, 100} {
		client := &benchMetricsClient{n: containers}
		var b strings.Builder
		WriteContainerPrometheus(context.Background(), &b, NewContainerCollector(client), EscapeLabelValue)
		if b.Len() == 0 {
			t.Fatalf("%d containers: scrape wrote nothing", containers)
		}

		total := 0
		for i := 0; i < containers; i++ {
			label := fmt.Sprintf(`id="%064x",name="service-%d",image="registry.example.com/team/service:1.2.3"`, i, i)
			total += len(label) + 64
		}
		need := total*(len(containerStates)+len(containerHealthStatuses)+5) + 2048
		var ref strings.Builder
		ref.Grow(need)
		if b.Cap() != ref.Cap() {
			t.Errorf("%d containers: builder cap = %d, want %d (the Grow(%d) reservation; output len %d)",
				containers, b.Cap(), ref.Cap(), need, b.Len())
		}
	}
}
