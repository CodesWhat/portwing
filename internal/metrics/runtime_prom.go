// SPDX-License-Identifier: MIT

package metrics

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/codeswhat/portwing/internal/docker"
)

// DockerMetricsClient is the Docker API subset required for Prometheus
// per-container metrics.
type DockerMetricsClient interface {
	ListContainers(ctx context.Context, all bool) ([]docker.ContainerJSON, error)
	ContainerStats(ctx context.Context, id string) (*docker.ContainerStatsResponse, error)
}

type podmanHealthClient interface {
	IsPodman() bool
	InspectContainer(ctx context.Context, id string) (*docker.ContainerInspect, error)
}

// WriteProcessPrometheus appends the process-level series every /metrics
// endpoint leads with: build info and uptime. Standard mode and the edge ops
// listener both call it so the two expose the same preamble.
func WriteProcessPrometheus(b *strings.Builder, version string, start time.Time) {
	fmt.Fprintf(b, "# HELP portwing_build_info Portwing agent build metadata.\n")
	fmt.Fprintf(b, "# TYPE portwing_build_info gauge\n")
	fmt.Fprintf(b, "portwing_build_info{version=\"%s\"} 1\n", EscapeLabelValue(version))
	fmt.Fprintf(b, "# HELP portwing_uptime_seconds Seconds since the agent started.\n")
	fmt.Fprintf(b, "# TYPE portwing_uptime_seconds gauge\n")
	fmt.Fprintf(b, "portwing_uptime_seconds %g\n", time.Since(start).Seconds())
}

// WriteHostPrometheus appends host resource metrics when collection succeeds.
//
// A host with no procfs cannot produce these numbers, so the resource series
// are omitted there rather than written as zeros, which a scraper could not
// tell apart from a real reading of a completely idle machine.
// portwing_host_metrics_supported carries that distinction explicitly, so a
// dashboard can show "unsupported" instead of a flat zero line.
func WriteHostPrometheus(b *strings.Builder, collector *Collector) {
	if collector == nil {
		return
	}
	host, err := collector.Collect()
	fmt.Fprintf(b, "# HELP portwing_host_metrics_supported Whether host resource metrics are available on this platform (1) or not (0).\n")
	fmt.Fprintf(b, "# TYPE portwing_host_metrics_supported gauge\n")
	if err != nil || host == nil {
		fmt.Fprintf(b, "portwing_host_metrics_supported 0\n")
		return
	}
	fmt.Fprintf(b, "portwing_host_metrics_supported 1\n")

	fmt.Fprintf(b, "# HELP portwing_host_cpu_usage_percent Host CPU usage percentage.\n")
	fmt.Fprintf(b, "# TYPE portwing_host_cpu_usage_percent gauge\n")
	fmt.Fprintf(b, "portwing_host_cpu_usage_percent %g\n", host.CPUUsage)
	fmt.Fprintf(b, "# HELP portwing_host_memory_total_bytes Host total memory in bytes.\n")
	fmt.Fprintf(b, "# TYPE portwing_host_memory_total_bytes gauge\n")
	fmt.Fprintf(b, "portwing_host_memory_total_bytes %d\n", host.MemoryTotal)
	fmt.Fprintf(b, "# HELP portwing_host_memory_used_bytes Host used memory in bytes.\n")
	fmt.Fprintf(b, "# TYPE portwing_host_memory_used_bytes gauge\n")
	fmt.Fprintf(b, "portwing_host_memory_used_bytes %d\n", host.MemoryUsed)
	writeHostDiskPrometheus(b, host)
	fmt.Fprintf(b, "# HELP portwing_host_network_receive_bytes_total Host network bytes received (all non-lo interfaces).\n")
	fmt.Fprintf(b, "# TYPE portwing_host_network_receive_bytes_total counter\n")
	fmt.Fprintf(b, "portwing_host_network_receive_bytes_total %d\n", host.NetworkRxBytes)
	fmt.Fprintf(b, "# HELP portwing_host_network_transmit_bytes_total Host network bytes transmitted (all non-lo interfaces).\n")
	fmt.Fprintf(b, "# TYPE portwing_host_network_transmit_bytes_total counter\n")
	fmt.Fprintf(b, "portwing_host_network_transmit_bytes_total %d\n", host.NetworkTxBytes)
}

// writeHostDiskPrometheus appends the disk series, guarded by its own
// availability gauge.
//
// Disk needs no procfs but does need a readable Docker data root, so it fails
// independently of everything portwing_host_metrics_supported covers and needs
// its own signal. When the statfs fails the byte series are omitted rather than
// written as zeros, which a scraper cannot tell apart from an empty disk; the
// gauge is what stays behind so their absence is legible instead of silent.
func writeHostDiskPrometheus(b *strings.Builder, host *HostMetrics) {
	fmt.Fprintf(b, "# HELP portwing_host_disk_metrics_available Whether host disk usage could be read from the Docker data root (1) or not (0).\n")
	fmt.Fprintf(b, "# TYPE portwing_host_disk_metrics_available gauge\n")
	if !host.DiskMetricsAvailable {
		fmt.Fprintf(b, "portwing_host_disk_metrics_available 0\n")
		return
	}
	fmt.Fprintf(b, "portwing_host_disk_metrics_available 1\n")

	fmt.Fprintf(b, "# HELP portwing_host_disk_total_bytes Host total disk space in bytes.\n")
	fmt.Fprintf(b, "# TYPE portwing_host_disk_total_bytes gauge\n")
	fmt.Fprintf(b, "portwing_host_disk_total_bytes %d\n", host.DiskTotal)
	fmt.Fprintf(b, "# HELP portwing_host_disk_used_bytes Host used disk space in bytes.\n")
	fmt.Fprintf(b, "# TYPE portwing_host_disk_used_bytes gauge\n")
	fmt.Fprintf(b, "portwing_host_disk_used_bytes %d\n", host.DiskUsed)
}

// ContainerCollector samples per-container Docker metrics for one Docker
// client and shares a single in-flight collection between overlapping scrapes.
//
// Collection used to be per-call, so every scrape started its own eight-worker
// stats pool: N scrapes landing together cost Docker N ListContainers calls
// and N stats requests per container. Two Prometheus jobs, or a retry fired
// while a slow scrape is still running, hit exactly that. Callers keep one
// collector per client for the life of the process — building a fresh one per
// scrape brings the per-scrape pool straight back.
type ContainerCollector struct {
	client DockerMetricsClient

	mu     sync.Mutex
	flight *containerFlight
}

// containerFlight is one collection in progress. done is closed once results
// is set, and waiters counts the scrapes still interested in it.
type containerFlight struct {
	done    chan struct{}
	results []containerResult
	waiters int
	cancel  context.CancelFunc
}

// containerResult is one container's sampled metrics.
type containerResult struct {
	id    string
	name  string
	image string
	cpu   float64
	memU  uint64
	memL  uint64
	rxB   uint64
	txB   uint64

	// state comes from the container list. An empty health means the
	// Podman inspect needed to determine it failed. hasStats is false for
	// containers that aren't running or whose stats call failed.
	state    string
	health   string
	hasStats bool
}

// NewContainerCollector returns a collector that samples client.
func NewContainerCollector(client DockerMetricsClient) *ContainerCollector {
	return &ContainerCollector{client: client}
}

// collect returns the sampled containers, joining the collection already in
// flight when there is one rather than starting a second pool against the same
// Docker daemon.
func (c *ContainerCollector) collect(ctx context.Context) []containerResult {
	c.mu.Lock()
	flight := c.flight
	if flight == nil {
		// The collection runs on a context of its own, cancelled when the
		// last waiter leaves rather than when the scrape that started it
		// does: otherwise one scraper hanging up would abort a collection the
		// others are still waiting on. A collection nobody waits on is still
		// cancelled immediately, exactly as a per-scrape one was.
		flightCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
		flight = &containerFlight{done: make(chan struct{}), waiters: 1, cancel: cancel}
		c.flight = flight
		c.mu.Unlock()
		go c.run(flightCtx, flight)
	} else {
		flight.waiters++
		c.mu.Unlock()
	}

	select {
	case <-flight.done:
		c.leave(flight)
		return flight.results
	case <-ctx.Done():
		c.leave(flight)
		return nil
	}
}

// run samples every container and publishes the results to the waiters. It
// clears the flight before publishing so the next scrape starts a fresh
// collection instead of reading these results back as an untimed cache.
func (c *ContainerCollector) run(ctx context.Context, flight *containerFlight) {
	results := collectContainers(ctx, c.client)

	c.mu.Lock()
	flight.results = results
	if c.flight == flight {
		c.flight = nil
	}
	c.mu.Unlock()

	close(flight.done)
}

// leave drops one waiter from flight and cancels the collection when it was
// the last one still waiting.
func (c *ContainerCollector) leave(flight *containerFlight) {
	c.mu.Lock()
	flight.waiters--
	last := flight.waiters == 0
	if last && c.flight == flight {
		c.flight = nil
	}
	c.mu.Unlock()

	if last {
		flight.cancel()
	}
}

// containerStates are the values of the Docker list API's State field. The
// state gauge writes one series per value so a state that doesn't apply reads
// 0 rather than being absent.
var containerStates = []string{"created", "running", "paused", "restarting", "removing", "exited", "dead"}

// containerHealthStatuses are the values of the health gauge's status label.
// "none" means the container has no reported health status.
var containerHealthStatuses = []string{"healthy", "unhealthy", "starting", "none"}

// healthFromStatus reads the health suffix the list API appends to a running
// container's Status text, for example "Up 5 minutes (healthy)",
// "Up 5 minutes (unhealthy)" or "Up 3 seconds (health: starting)". That avoids
// an inspect call per container per scrape.
func healthFromStatus(status string) string {
	switch {
	case strings.Contains(status, "(unhealthy)"):
		return "unhealthy"
	case strings.Contains(status, "(healthy)"):
		return "healthy"
	case strings.Contains(status, "(health: starting)"):
		return "starting"
	default:
		return "none"
	}
}

const containerMetricsRequestTimeout = 10 * time.Second

// inspectHealth reads the health status missing from Podman's list response.
// An empty result omits the health series when the inspect fails.
func inspectHealth(ctx context.Context, client podmanHealthClient, id string) string {
	ctx, cancel := context.WithTimeout(ctx, containerMetricsRequestTimeout)
	defer cancel()
	inspect, err := client.InspectContainer(ctx, id)
	if err != nil {
		return ""
	}
	if health := inspect.State.Health; health != nil {
		switch health.Status {
		case "healthy", "unhealthy", "starting":
			return health.Status
		}
	}
	return "none"
}

// collectContainers lists every container, then uses the same eight workers
// for Podman health inspection and stats sampling. Each request has a
// ten-second timeout.
func collectContainers(ctx context.Context, client DockerMetricsClient) []containerResult {
	containers, err := client.ListContainers(ctx, true)
	if err != nil || len(containers) == 0 {
		return nil
	}

	podmanClient, ok := client.(podmanHealthClient)
	if ok && !podmanClient.IsPodman() {
		podmanClient = nil
	}

	const maxWorkers = 8
	results := make([]containerResult, len(containers))
	workerCount := min(maxWorkers, len(containers))
	jobs := make(chan int)
	var wg sync.WaitGroup
	for range workerCount {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for idx := range jobs {
				container := containers[idx]
				name := container.ID
				if len(container.Names) > 0 {
					name = strings.TrimPrefix(container.Names[0], "/")
				}
				base := containerResult{
					id:     container.ID,
					name:   name,
					image:  container.Image,
					state:  container.State,
					health: healthFromStatus(container.Status),
				}
				if podmanClient != nil && base.health == "none" && (container.State == "running" || container.State == "paused") {
					base.health = inspectHealth(ctx, podmanClient, container.ID)
				}
				if container.State != "" && container.State != "running" {
					results[idx] = base
					continue
				}
				statsCtx, cancel := context.WithTimeout(ctx, containerMetricsRequestTimeout)
				stats, err := client.ContainerStats(statsCtx, container.ID)
				cancel()
				if err != nil {
					results[idx] = base
					continue
				}

				var rxBytes, txBytes uint64
				for _, network := range stats.Networks {
					rxBytes += network.RxBytes
					txBytes += network.TxBytes
				}
				base.cpu = float64(stats.CPUStats.CPUUsage.TotalUsage) / 1e9
				base.memU = stats.MemoryStats.Usage
				base.memL = stats.MemoryStats.Limit
				base.rxB = rxBytes
				base.txB = txBytes
				base.hasStats = true
				results[idx] = base
			}
		}()
	}
	for i := range containers {
		jobs <- i
	}
	close(jobs)
	wg.Wait()

	valid := make([]containerResult, 0, len(results))
	for _, result := range results {
		if result.id != "" {
			valid = append(valid, result)
		}
	}
	return valid
}

// WriteContainerPrometheus appends per-container Docker metrics sampled by
// collector. Collection is bounded to eight concurrent daemon requests, each
// with a ten-second timeout, and concurrent scrapes share one collection
// instead of each starting a pool of their own.
func WriteContainerPrometheus(
	ctx context.Context,
	b *strings.Builder,
	collector *ContainerCollector,
	escapeLabel func(string) string,
) {
	if collector == nil || collector.client == nil {
		return
	}
	valid := collector.collect(ctx)
	if len(valid) == 0 {
		return
	}

	// Each container's label set is escaped once and reused by every series it
	// appears in, so a scrape does one escape pass per container instead of
	// one per series, and the series are appended rather than formatted.
	labels := make([]string, len(valid))
	total := 0
	for i, result := range valid {
		labels[i] = `id="` + escapeLabel(result.id) + `",name="` + escapeLabel(result.name) + `",image="` + escapeLabel(result.image) + `"`
		total += len(labels[i]) + 64
	}
	// Seven resource series, eleven one-hot series, and their headers.
	b.Grow(total*(len(containerStates)+len(containerHealthStatuses)+5) + 2048)

	scratch := make([]byte, 0, 32)
	// emit writes name{labels[,extraKey="extraVal"]} value, where the value is
	// built by the caller into scratch.
	emit := func(name, lbl, extra string, value []byte) {
		b.WriteString(name)
		b.WriteByte('{')
		b.WriteString(lbl)
		b.WriteString(extra)
		b.WriteString("} ")
		b.Write(value)
		b.WriteByte('\n')
	}
	uintVal := func(v uint64) []byte { return strconv.AppendUint(scratch[:0], v, 10) }

	fmt.Fprintf(b, "# HELP container_cpu_usage_seconds_total Cumulative CPU time consumed by the container in seconds.\n")
	fmt.Fprintf(b, "# TYPE container_cpu_usage_seconds_total counter\n")
	stats := make([]int, 0, len(valid))
	for i, result := range valid {
		if result.hasStats {
			stats = append(stats, i)
		}
	}
	for _, i := range stats {
		emit("container_cpu_usage_seconds_total", labels[i], "", strconv.AppendFloat(scratch[:0], valid[i].cpu, 'g', -1, 64))
	}
	fmt.Fprintf(b, "# HELP container_memory_usage_bytes Current memory usage of the container in bytes.\n")
	fmt.Fprintf(b, "# TYPE container_memory_usage_bytes gauge\n")
	for _, i := range stats {
		emit("container_memory_usage_bytes", labels[i], "", uintVal(valid[i].memU))
	}
	fmt.Fprintf(b, "# HELP container_spec_memory_limit_bytes Memory limit configured for the container in bytes.\n")
	fmt.Fprintf(b, "# TYPE container_spec_memory_limit_bytes gauge\n")
	for _, i := range stats {
		if valid[i].memL == 0 {
			continue
		}
		emit("container_spec_memory_limit_bytes", labels[i], "", uintVal(valid[i].memL))
	}
	fmt.Fprintf(b, "# HELP container_network_receive_bytes_total Cumulative bytes received by the container across all network interfaces.\n")
	fmt.Fprintf(b, "# TYPE container_network_receive_bytes_total counter\n")
	for _, i := range stats {
		emit("container_network_receive_bytes_total", labels[i], "", uintVal(valid[i].rxB))
	}
	fmt.Fprintf(b, "# HELP container_network_transmit_bytes_total Cumulative bytes transmitted by the container across all network interfaces.\n")
	fmt.Fprintf(b, "# TYPE container_network_transmit_bytes_total counter\n")
	for _, i := range stats {
		emit("container_network_transmit_bytes_total", labels[i], "", uintVal(valid[i].txB))
	}
	fmt.Fprintf(b, "# HELP portwing_container_state Container lifecycle state: 1 for the container's current state, 0 for the others.\n")
	fmt.Fprintf(b, "# TYPE portwing_container_state gauge\n")
	stateExtras := make([]string, len(containerStates))
	for j, state := range containerStates {
		stateExtras[j] = `,state="` + state + `"`
	}
	for i, result := range valid {
		for j, state := range containerStates {
			emit("portwing_container_state", labels[i], stateExtras[j], strconv.AppendInt(scratch[:0], int64(boolGauge(result.state == state)), 10))
		}
	}
	fmt.Fprintf(b, "# HELP portwing_container_health_status Container healthcheck status: 1 for the container's current status, 0 for the others. none means the container has no reported health status.\n")
	fmt.Fprintf(b, "# TYPE portwing_container_health_status gauge\n")
	healthExtras := make([]string, len(containerHealthStatuses))
	for j, status := range containerHealthStatuses {
		healthExtras[j] = `,status="` + status + `"`
	}
	for i, result := range valid {
		if result.health == "" {
			continue
		}
		for j, status := range containerHealthStatuses {
			emit("portwing_container_health_status", labels[i], healthExtras[j], strconv.AppendInt(scratch[:0], int64(boolGauge(result.health == status)), 10))
		}
	}
}

func boolGauge(v bool) int {
	if v {
		return 1
	}
	return 0
}
