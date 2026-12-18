// SPDX-License-Identifier: MIT

package metrics_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"runtime"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/codeswhat/portwing/internal/docker"
	"github.com/codeswhat/portwing/internal/metrics"
)

type dockerMetricsFake struct {
	containers []docker.ContainerJSON
	listErr    error
	stats      map[string]*docker.ContainerStatsResponse
	statsErr   map[string]error
}

type blockingDockerMetricsFake struct {
	containers []docker.ContainerJSON
	entered    chan struct{}
	release    <-chan struct{}
	active     atomic.Int64
	maximum    atomic.Int64
}

func (f *blockingDockerMetricsFake) ListContainers(context.Context, bool) ([]docker.ContainerJSON, error) {
	return f.containers, nil
}

func (f *blockingDockerMetricsFake) ContainerStats(ctx context.Context, _ string) (*docker.ContainerStatsResponse, error) {
	active := f.active.Add(1)
	defer f.active.Add(-1)
	for {
		maximum := f.maximum.Load()
		if active <= maximum || f.maximum.CompareAndSwap(maximum, active) {
			break
		}
	}
	f.entered <- struct{}{}
	select {
	case <-f.release:
		return &docker.ContainerStatsResponse{}, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (f *dockerMetricsFake) ListContainers(context.Context, bool) ([]docker.ContainerJSON, error) {
	return f.containers, f.listErr
}

func (f *dockerMetricsFake) ContainerStats(
	_ context.Context,
	id string,
) (*docker.ContainerStatsResponse, error) {
	if err := f.statsErr[id]; err != nil {
		return nil, err
	}
	return f.stats[id], nil
}

func mustContainerStats(t *testing.T, raw string) *docker.ContainerStatsResponse {
	t.Helper()
	var stats docker.ContainerStatsResponse
	if err := json.Unmarshal([]byte(raw), &stats); err != nil {
		t.Fatalf("decode stats fixture: %v", err)
	}
	return &stats
}

func TestWriteHostPrometheus(t *testing.T) {
	t.Parallel()

	var b strings.Builder
	metrics.WriteHostPrometheus(&b, nil)
	if b.Len() != 0 {
		t.Fatalf("nil collector wrote metrics: %q", b.String())
	}

	metrics.WriteHostPrometheus(&b, metrics.NewCollector(t.TempDir(), false))
	body := b.String()
	if !strings.Contains(body, "portwing_host_metrics_supported ") {
		t.Fatalf("missing support gauge in host metrics:\n%s", body)
	}
	if strings.Contains(body, "portwing_host_metrics_supported 0") {
		// No procfs on this platform. The resource series are deliberately
		// absent rather than zero-valued, so there is nothing further to
		// assert; the support gauge above is the whole contract here.
		return
	}
	for _, want := range []string{
		"portwing_host_cpu_usage_percent",
		"portwing_host_memory_total_bytes",
		"portwing_host_memory_used_bytes",
		"portwing_host_disk_metrics_available ",
		"portwing_host_network_receive_bytes_total",
		"portwing_host_network_transmit_bytes_total",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("missing %q in host metrics:\n%s", want, body)
		}
	}
	// The disk byte series and the gauge must never disagree: exporting one
	// without the other is the zero-vs-unmeasured ambiguity this gauge exists
	// to remove.
	diskUp := strings.Contains(body, "portwing_host_disk_metrics_available 1")
	if diskUp != strings.Contains(body, "portwing_host_disk_total_bytes") {
		t.Errorf("disk availability gauge and disk series disagree:\n%s", body)
	}
}

func TestWriteContainerPrometheus(t *testing.T) {
	t.Parallel()

	stats := mustContainerStats(t, `{
		"cpu_stats":{"cpu_usage":{"total_usage":2500000000}},
		"memory_stats":{"usage":1024,"limit":4096},
		"networks":{
			"eth0":{"rx_bytes":10,"tx_bytes":20},
			"eth1":{"rx_bytes":30,"tx_bytes":40}
		}
	}`)
	noLimitStats := mustContainerStats(t, `{
		"cpu_stats":{"cpu_usage":{"total_usage":1000000000}},
		"memory_stats":{"usage":512,"limit":0},
		"networks":{}
	}`)
	client := &dockerMetricsFake{
		containers: []docker.ContainerJSON{
			{ID: `one"id`, Names: []string{"/api\nworker"}, Image: `repo\image:v1`},
			{ID: "two", Image: "repo/worker:v2"},
			{ID: "failed", Names: []string{"/ignored"}, Image: "repo/fail:v1"},
		},
		stats: map[string]*docker.ContainerStatsResponse{
			`one"id`: stats,
			"two":    noLimitStats,
		},
		statsErr: map[string]error{"failed": errors.New("stats unavailable")},
	}

	var b strings.Builder
	metrics.WriteContainerPrometheus(context.Background(), &b, metrics.NewContainerCollector(client), metrics.EscapeLabelValue)
	body := b.String()
	for _, want := range []string{
		`container_cpu_usage_seconds_total{id="one\"id",name="api\nworker",image="repo\\image:v1"} 2.5`,
		`container_cpu_usage_seconds_total{id="two",name="two",image="repo/worker:v2"} 1`,
		`container_memory_usage_bytes{id="one\"id",name="api\nworker",image="repo\\image:v1"} 1024`,
		`container_spec_memory_limit_bytes{id="one\"id",name="api\nworker",image="repo\\image:v1"} 4096`,
		`container_network_receive_bytes_total{id="one\"id",name="api\nworker",image="repo\\image:v1"} 40`,
		`container_network_transmit_bytes_total{id="one\"id",name="api\nworker",image="repo\\image:v1"} 60`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("missing %q in container metrics:\n%s", want, body)
		}
	}
	for _, series := range []string{"container_cpu_usage_seconds_total", "container_memory_usage_bytes", "container_network_receive_bytes_total"} {
		if strings.Contains(body, series+`{id="failed"`) {
			t.Fatalf("failed stats collection produced %s:\n%s", series, body)
		}
	}
	if strings.Contains(body, `container_spec_memory_limit_bytes{id="two"`) {
		t.Fatalf("zero memory limit should be omitted:\n%s", body)
	}
}

func TestWriteContainerPrometheusNoData(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		collector *metrics.ContainerCollector
	}{
		{name: "nil collector"},
		{name: "nil client", collector: metrics.NewContainerCollector(nil)},
		{
			name: "list error",
			collector: metrics.NewContainerCollector(&dockerMetricsFake{
				listErr: errors.New("list unavailable"),
			}),
		},
		{
			// Kills the INVERT_LOGICAL mutant at runtime_prom.go:194:16
			// (`err != nil || len(containers) == 0` turned into `&&`). A list
			// error alongside a non-empty containers slice whose stats are
			// fully populated is the case that discriminates AND from OR:
			// real code short-circuits true on err != nil alone and returns
			// immediately with no output. The mutant requires len==0 too;
			// since it is not, the mutant proceeds to fetch stats and emit a
			// clean, complete metrics line for c1 instead of nothing.
			name: "list error with usable container data",
			collector: metrics.NewContainerCollector(&dockerMetricsFake{
				listErr:    errors.New("list unavailable"),
				containers: []docker.ContainerJSON{{ID: "c1"}},
				stats: map[string]*docker.ContainerStatsResponse{
					"c1": mustContainerStats(t, `{"cpu_stats":{"cpu_usage":{"total_usage":1000000000}},"memory_stats":{"usage":100,"limit":200},"networks":{}}`),
				},
			}),
		},
		{
			name:      "empty list",
			collector: metrics.NewContainerCollector(&dockerMetricsFake{}),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			var b strings.Builder
			metrics.WriteContainerPrometheus(context.Background(), &b, tt.collector, noEscape)
			if b.Len() != 0 {
				t.Fatalf("unexpected metrics without usable data:\n%s", b.String())
			}
		})
	}
}

// TestWriteContainerPrometheusEmitsMemoryLimitAfterZeroLimit verifies the
// container_spec_memory_limit_bytes emission loop keeps going past a
// zero-limit result to emit a later, valid nonzero-limit result, killing the
// INVERT_LOOPCTRL mutant at runtime_prom.go:287:4 (`continue` -> `break`).
// The first container's memory_stats.limit is 0; the second's is nonzero.
// `valid` preserves container/index order (results[idx] is written by
// index, and valid iterates results in index order regardless of goroutine
// scheduling), so the zero-limit result comes first. Real code's `continue`
// skips only that result and still reaches and emits the second, nonzero
// result's line. The mutant's `break` stops the entire loop at the first
// (zero-limit) result, permanently missing the second result's line even
// though it is valid.
func TestWriteContainerPrometheusEmitsMemoryLimitAfterZeroLimit(t *testing.T) {
	t.Parallel()

	zeroLimitStats := mustContainerStats(t, `{
		"cpu_stats":{"cpu_usage":{"total_usage":1000000000}},
		"memory_stats":{"usage":100,"limit":0},
		"networks":{}
	}`)
	hasLimitStats := mustContainerStats(t, `{
		"cpu_stats":{"cpu_usage":{"total_usage":1000000000}},
		"memory_stats":{"usage":200,"limit":4096},
		"networks":{}
	}`)
	client := &dockerMetricsFake{
		containers: []docker.ContainerJSON{
			{ID: "zero-limit"},
			{ID: "has-limit"},
		},
		stats: map[string]*docker.ContainerStatsResponse{
			"zero-limit": zeroLimitStats,
			"has-limit":  hasLimitStats,
		},
	}

	var b strings.Builder
	metrics.WriteContainerPrometheus(context.Background(), &b, metrics.NewContainerCollector(client), noEscape)
	body := b.String()

	if !strings.Contains(body, `container_spec_memory_limit_bytes{id="has-limit",name="has-limit",image=""} 4096`) {
		t.Fatalf("missing memory limit line for the container after the zero-limit one:\n%s", body)
	}
	if strings.Contains(body, `container_spec_memory_limit_bytes{id="zero-limit"`) {
		t.Fatalf("zero memory limit should be omitted:\n%s", body)
	}
}

func TestWriteContainerPrometheusUsesFixedWorkerPool(t *testing.T) {
	const containerCount = 512
	containers := make([]docker.ContainerJSON, containerCount)
	for i := range containers {
		containers[i].ID = "container-" + strconv.Itoa(i)
	}
	release := make(chan struct{})
	client := &blockingDockerMetricsFake{
		containers: containers,
		entered:    make(chan struct{}, containerCount),
		release:    release,
	}

	before := runtime.NumGoroutine()
	done := make(chan struct{})
	go func() {
		defer close(done)
		var b strings.Builder
		metrics.WriteContainerPrometheus(context.Background(), &b, metrics.NewContainerCollector(client), noEscape)
	}()

	for i := 0; i < 8; i++ {
		select {
		case <-client.entered:
		case <-time.After(time.Second):
			t.Fatal("timed out waiting for stats workers")
		}
	}
	after := runtime.NumGoroutine()
	if delta := after - before; delta > 20 {
		close(release)
		<-done
		t.Fatalf("container scrape added %d goroutines, want at most 20", delta)
	}
	close(release)
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("container scrape did not finish")
	}
	if got := client.maximum.Load(); got > 8 {
		t.Fatalf("maximum concurrent stats calls = %d, want at most 8", got)
	}
}

// countingDockerMetricsFake counts the Docker calls a collection makes and
// holds every stats call open until the test releases it, so a second scrape
// can be shown to arrive while the first collection is still running.
type countingDockerMetricsFake struct {
	containers []docker.ContainerJSON
	lists      atomic.Int64
	statsCalls atomic.Int64
	cancelled  atomic.Int64
	entered    chan struct{}
	release    chan struct{}
}

func (f *countingDockerMetricsFake) ListContainers(context.Context, bool) ([]docker.ContainerJSON, error) {
	f.lists.Add(1)
	return f.containers, nil
}

func (f *countingDockerMetricsFake) ContainerStats(ctx context.Context, _ string) (*docker.ContainerStatsResponse, error) {
	f.statsCalls.Add(1)
	f.entered <- struct{}{}
	select {
	case <-f.release:
		return &docker.ContainerStatsResponse{}, nil
	case <-ctx.Done():
		f.cancelled.Add(1)
		return nil, ctx.Err()
	}
}

// TestWriteContainerPrometheusSharesOneCollection asserts that scrapes
// overlapping in time cost Docker exactly one collection: one ListContainers
// and one stats request per container between them, not one of each per
// scrape. A second scrape is only released once it has provably joined the
// collection already in flight, so the test cannot pass by accident on a
// scheduling order where the scrapes never overlapped.
func TestWriteContainerPrometheusSharesOneCollection(t *testing.T) {
	t.Parallel()

	const containerCount = 3
	containers := make([]docker.ContainerJSON, containerCount)
	for i := range containers {
		containers[i].ID = "container-" + strconv.Itoa(i)
	}
	client := &countingDockerMetricsFake{
		containers: containers,
		entered:    make(chan struct{}, containerCount),
		release:    make(chan struct{}),
	}
	collector := metrics.NewContainerCollector(client)

	bodies := make(chan string, 2)
	scrape := func() {
		var b strings.Builder
		metrics.WriteContainerPrometheus(context.Background(), &b, collector, noEscape)
		bodies <- b.String()
	}

	go scrape()
	// The first scrape's pool is now blocked inside ContainerStats, so its
	// collection cannot finish before the second scrape arrives.
	select {
	case <-client.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for the first scrape's stats call")
	}

	go scrape()
	joined := collector.WaitForContainerWaiters(2, 5*time.Second)
	close(client.release)
	if !joined {
		t.Fatal("second scrape did not join the collection already in flight")
	}

	first := <-bodies
	second := <-bodies
	if first != second {
		t.Errorf("scrapes sharing a collection reported different metrics:\nfirst:\n%s\nsecond:\n%s", first, second)
	}
	if !strings.Contains(first, `container_cpu_usage_seconds_total{id="container-0"`) {
		t.Errorf("missing container series in shared scrape output:\n%s", first)
	}

	if got := client.lists.Load(); got != 1 {
		t.Errorf("ListContainers calls = %d, want 1", got)
	}
	if got := client.statsCalls.Load(); got != containerCount {
		t.Errorf("ContainerStats calls = %d, want %d", got, containerCount)
	}
}

// TestWriteContainerPrometheusCollectsAgainAfterFlight is the other half of
// the sharing rule: sharing lasts only as long as a collection is in flight.
// A scrape arriving after the previous one finished must sample Docker again
// rather than replay the finished collection's results, which would turn the
// deduplication into a cache with no expiry.
func TestWriteContainerPrometheusCollectsAgainAfterFlight(t *testing.T) {
	t.Parallel()

	release := make(chan struct{})
	close(release)
	client := &countingDockerMetricsFake{
		containers: []docker.ContainerJSON{{ID: "container-0"}},
		entered:    make(chan struct{}, 2),
		release:    release,
	}
	collector := metrics.NewContainerCollector(client)

	for range 2 {
		var b strings.Builder
		metrics.WriteContainerPrometheus(context.Background(), &b, collector, noEscape)
		if !strings.Contains(b.String(), `container_cpu_usage_seconds_total{id="container-0"`) {
			t.Fatalf("missing container series:\n%s", b.String())
		}
	}

	if got := client.lists.Load(); got != 2 {
		t.Errorf("ListContainers calls = %d, want 2 across two sequential scrapes", got)
	}
}

// TestWriteContainerPrometheusAbandonsACollectionNobodyWaitsOn covers the
// other side of the sharing rule: the collection outlives the scrape that
// started it only while some scrape is still waiting on it. When the last one
// gives up — a scraper that hung up mid-scrape, so its request context is
// cancelled — the collection is cancelled with it rather than left running
// against Docker, and the next scrape samples fresh instead of joining the
// abandoned collection.
func TestWriteContainerPrometheusAbandonsACollectionNobodyWaitsOn(t *testing.T) {
	t.Parallel()

	client := &countingDockerMetricsFake{
		containers: []docker.ContainerJSON{{ID: "container-0"}},
		entered:    make(chan struct{}, 2),
		release:    make(chan struct{}),
	}
	collector := metrics.NewContainerCollector(client)

	ctx, cancel := context.WithCancel(context.Background())
	bodies := make(chan string, 1)
	go func() {
		var b strings.Builder
		metrics.WriteContainerPrometheus(ctx, &b, collector, noEscape)
		bodies <- b.String()
	}()

	// The collection is now blocked in ContainerStats, so cancelling here
	// leaves it with no waiters while it is still the collector's current
	// flight.
	select {
	case <-client.entered:
	case <-time.After(5 * time.Second):
		cancel()
		t.Fatal("timed out waiting for the scrape's stats call")
	}
	cancel()

	select {
	case body := <-bodies:
		if body != "" {
			t.Errorf("abandoned scrape wrote metrics:\n%s", body)
		}
	case <-time.After(5 * time.Second):
		close(client.release)
		t.Fatal("cancelled scrape did not return")
	}

	// The collection must stop with its last waiter instead of running on
	// against Docker: release is never closed, so only cancellation can end
	// the blocked stats call.
	waitFor(t, 5*time.Second, func() bool { return client.cancelled.Load() == 1 })

	close(client.release)
	var b strings.Builder
	metrics.WriteContainerPrometheus(context.Background(), &b, collector, noEscape)
	// The second scrape has to sample again; joining the abandoned flight
	// would have handed it that collection's empty results.
	if !strings.Contains(b.String(), `container_cpu_usage_seconds_total{id="container-0"`) {
		t.Errorf("scrape after an abandoned collection returned no metrics:\n%s", b.String())
	}
	if got := client.lists.Load(); got != 2 {
		t.Errorf("ListContainers calls = %d, want 2", got)
	}
}

// waitFor blocks until cond holds or the timeout expires, failing the test in
// the second case. It suits conditions a goroutine reaches on its own — a
// cancelled Docker call unwinding, say — where there is nothing to receive on.
func waitFor(t *testing.T, timeout time.Duration, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for condition")
		}
		time.Sleep(time.Millisecond)
	}
}

func TestWriteContainerPrometheusStateAndHealth(t *testing.T) {
	t.Parallel()

	stats := mustContainerStats(t, `{"cpu_stats":{"cpu_usage":{"total_usage":1}},"memory_stats":{"usage":1,"limit":2},"networks":{}}`)
	client := &dockerMetricsFake{
		containers: []docker.ContainerJSON{
			{ID: "up", Names: []string{"/up"}, Image: "img:1", State: "running", Status: "Up 5 minutes (healthy)"},
			{ID: "sick", Names: []string{"/sick"}, Image: "img:2", State: "running", Status: "Up 5 minutes (unhealthy)"},
			{ID: "boot", Names: []string{"/boot"}, Image: "img:3", State: "running", Status: "Up 2 seconds (health: starting)"},
			{ID: "down", Names: []string{"/down"}, Image: "img:4", State: "exited", Status: "Exited (1) 3 minutes ago"},
		},
		stats: map[string]*docker.ContainerStatsResponse{"up": stats, "sick": stats, "boot": stats},
		// A stats call for the exited container would fail the test.
		statsErr: map[string]error{"down": errors.New("stats must not be requested for a stopped container")},
	}

	var b strings.Builder
	metrics.WriteContainerPrometheus(context.Background(), &b, metrics.NewContainerCollector(client), metrics.EscapeLabelValue)
	body := b.String()

	for _, want := range []string{
		`portwing_container_state{id="up",name="up",image="img:1",state="running"} 1`,
		`portwing_container_state{id="up",name="up",image="img:1",state="exited"} 0`,
		`portwing_container_state{id="down",name="down",image="img:4",state="exited"} 1`,
		`portwing_container_state{id="down",name="down",image="img:4",state="running"} 0`,
		`portwing_container_health_status{id="up",name="up",image="img:1",status="healthy"} 1`,
		`portwing_container_health_status{id="up",name="up",image="img:1",status="none"} 0`,
		`portwing_container_health_status{id="sick",name="sick",image="img:2",status="unhealthy"} 1`,
		`portwing_container_health_status{id="boot",name="boot",image="img:3",status="starting"} 1`,
		`portwing_container_health_status{id="down",name="down",image="img:4",status="none"} 1`,
		`container_cpu_usage_seconds_total{id="up"`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("missing %q in:\n%s", want, body)
		}
	}
	if strings.Contains(body, `container_cpu_usage_seconds_total{id="down"`) ||
		strings.Contains(body, `container_memory_usage_bytes{id="down"`) {
		t.Errorf("exited container has resource series:\n%s", body)
	}
}

// A running container whose stats call fails still reports its state and
// health, and has no resource series.
func TestWriteContainerPrometheusRunningWithStatsErrorKeepsStateAndHealth(t *testing.T) {
	t.Parallel()

	client := &dockerMetricsFake{
		containers: []docker.ContainerJSON{
			{ID: "flaky", Names: []string{"/flaky"}, Image: "img:1", State: "running", Status: "Up 1 minute (healthy)"},
		},
		statsErr: map[string]error{"flaky": errors.New("stats unavailable")},
	}

	var b strings.Builder
	metrics.WriteContainerPrometheus(context.Background(), &b, metrics.NewContainerCollector(client), metrics.EscapeLabelValue)
	body := b.String()

	for _, want := range []string{
		`portwing_container_state{id="flaky",name="flaky",image="img:1",state="running"} 1`,
		`portwing_container_health_status{id="flaky",name="flaky",image="img:1",status="healthy"} 1`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("missing %q in:\n%s", want, body)
		}
	}
	if strings.Contains(body, `container_cpu_usage_seconds_total{id="flaky"`) {
		t.Errorf("container with failed stats has a cpu series:\n%s", body)
	}
}

func TestWriteContainerPrometheusDropsRemovedContainerSeries(t *testing.T) {
	t.Parallel()

	stats := mustContainerStats(t, `{"cpu_stats":{"cpu_usage":{"total_usage":1}},"memory_stats":{"usage":1,"limit":2},"networks":{}}`)
	client := &dockerMetricsFake{
		containers: []docker.ContainerJSON{
			{ID: "keep", Image: "img", State: "running"},
			{ID: "gone", Image: "img", State: "running"},
		},
		stats: map[string]*docker.ContainerStatsResponse{"keep": stats, "gone": stats},
	}
	collector := metrics.NewContainerCollector(client)

	var first strings.Builder
	metrics.WriteContainerPrometheus(context.Background(), &first, collector, metrics.EscapeLabelValue)
	if !strings.Contains(first.String(), `portwing_container_state{id="gone"`) {
		t.Fatalf("setup: gone container missing:\n%s", first.String())
	}

	client.containers = client.containers[:1]
	var second strings.Builder
	metrics.WriteContainerPrometheus(context.Background(), &second, collector, metrics.EscapeLabelValue)
	if strings.Contains(second.String(), `id="gone"`) {
		t.Errorf("removed container still has series:\n%s", second.String())
	}
	if !strings.Contains(second.String(), `portwing_container_state{id="keep"`) {
		t.Errorf("remaining container lost its series:\n%s", second.String())
	}
}

// A container that is not running, or whose stats call fails, is reported
// without figures and the pool moves on to the rest. More of them than workers
// would deadlock the producer if the worker quit instead of taking its next job.
func TestWriteContainerPrometheusManySkippedContainersStillReportEveryContainer(t *testing.T) {
	t.Parallel()

	const count = 24
	for _, tc := range []struct {
		name  string
		state string
		fail  bool
	}{
		{"not running", "exited", false},
		{"stats error", "running", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			client := &dockerMetricsFake{statsErr: map[string]error{}}
			for i := 0; i < count; i++ {
				id := fmt.Sprintf("c%02d", i)
				client.containers = append(client.containers, docker.ContainerJSON{ID: id, Names: []string{"/" + id}, Image: "img:1", State: tc.state, Status: "Up 1 minute"})
				if tc.fail {
					client.statsErr[id] = errors.New("stats unavailable")
				}
			}

			done := make(chan string, 1)
			go func() {
				var b strings.Builder
				metrics.WriteContainerPrometheus(context.Background(), &b, metrics.NewContainerCollector(client), metrics.EscapeLabelValue)
				done <- b.String()
			}()
			select {
			case body := <-done:
				for i := 0; i < count; i++ {
					want := fmt.Sprintf(`portwing_container_state{id="c%02d",name="c%02d",image="img:1",state="%s"} 1`, i, i, tc.state)
					if !strings.Contains(body, want) {
						t.Errorf("missing %q", want)
					}
				}
			case <-time.After(10 * time.Second):
				t.Fatal("collection did not finish: a skipped container stopped its worker")
			}
		})
	}
}

func TestWriteProcessPrometheus(t *testing.T) {
	t.Parallel()

	var b strings.Builder
	metrics.WriteProcessPrometheus(&b, `1.0"x\y`, time.Now().Add(-time.Second))

	lines := strings.Split(strings.TrimSuffix(b.String(), "\n"), "\n")
	if len(lines) != 6 {
		t.Fatalf("got %d lines, want 6:\n%s", len(lines), b.String())
	}
	wantPrefix := []string{
		"# HELP portwing_build_info Portwing agent build metadata.",
		"# TYPE portwing_build_info gauge",
		`portwing_build_info{version="` + metrics.EscapeLabelValue(`1.0"x\y`) + `"} 1`,
		"# HELP portwing_uptime_seconds Seconds since the agent started.",
		"# TYPE portwing_uptime_seconds gauge",
		"portwing_uptime_seconds ",
	}
	for i, want := range wantPrefix {
		if i == 5 {
			if !strings.HasPrefix(lines[i], want) {
				t.Fatalf("line %d = %q, want prefix %q", i, lines[i], want)
			}
			continue
		}
		if lines[i] != want {
			t.Fatalf("line %d = %q, want %q", i, lines[i], want)
		}
	}
	if strings.Contains(lines[2], `1.0"x`) {
		t.Fatalf("version label not escaped: %q", lines[2])
	}
	uptime, err := strconv.ParseFloat(strings.TrimPrefix(lines[5], "portwing_uptime_seconds "), 64)
	if err != nil || uptime < 1 {
		t.Fatalf("uptime line %q: value %v err %v, want a float >= 1", lines[5], uptime, err)
	}
}
