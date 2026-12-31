// SPDX-License-Identifier: MIT

package metrics

import (
	"maps"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"
)

// These types encode the OTLP/HTTP JSON metrics fields Portwing emits.
type otlpRequest struct {
	ResourceMetrics []otlpResourceMetrics `json:"resourceMetrics"`
}

type otlpResourceMetrics struct {
	Resource     otlpAttributes     `json:"resource"`
	ScopeMetrics []otlpScopeMetrics `json:"scopeMetrics"`
}

type otlpScopeMetrics struct {
	Scope   otlpScope    `json:"scope"`
	Metrics []otlpMetric `json:"metrics"`
}

type otlpScope struct {
	Name    string `json:"name"`
	Version string `json:"version"`
}

type otlpAttributes struct {
	Attributes []otlpAttribute `json:"attributes,omitempty"`
}

type otlpAttribute struct {
	Key   string          `json:"key"`
	Value otlpStringValue `json:"value"`
}

type otlpStringValue struct {
	StringValue string `json:"stringValue"`
}

func otlpAttr(key, value string) otlpAttribute {
	return otlpAttribute{Key: key, Value: otlpStringValue{StringValue: value}}
}

type otlpMetric struct {
	Name      string         `json:"name"`
	Unit      string         `json:"unit,omitempty"`
	Gauge     *otlpGauge     `json:"gauge,omitempty"`
	Sum       *otlpSum       `json:"sum,omitempty"`
	Histogram *otlpHistogram `json:"histogram,omitempty"`
}

type otlpGauge struct {
	DataPoints []otlpNumberPoint `json:"dataPoints"`
}

type otlpSum struct {
	DataPoints             []otlpNumberPoint `json:"dataPoints"`
	AggregationTemporality int               `json:"aggregationTemporality"`
	IsMonotonic            bool              `json:"isMonotonic"`
}

type otlpHistogram struct {
	DataPoints             []otlpHistogramPoint `json:"dataPoints"`
	AggregationTemporality int                  `json:"aggregationTemporality"`
}

type otlpNumberPoint struct {
	otlpAttributes
	StartTimeUnixNano string   `json:"startTimeUnixNano,omitempty"`
	TimeUnixNano      string   `json:"timeUnixNano"`
	AsInt             string   `json:"asInt,omitempty"`
	AsDouble          *float64 `json:"asDouble,omitempty"`
}

type otlpHistogramPoint struct {
	StartTimeUnixNano string                  `json:"startTimeUnixNano"`
	TimeUnixNano      string                  `json:"timeUnixNano"`
	Count             uint64                  `json:"count,string"`
	Sum               float64                 `json:"sum"`
	BucketCounts      []string                `json:"bucketCounts"`
	ExplicitBounds    [numHistBuckets]float64 `json:"explicitBounds"`
}

const otlpCumulative = 2

type otlpTimes struct {
	start, end string
}

func (ts otlpTimes) counter(value uint64, attrs ...otlpAttribute) otlpNumberPoint {
	point := otlpNumberPoint{
		StartTimeUnixNano: ts.start,
		TimeUnixNano:      ts.end,
		otlpAttributes:    otlpAttributes{Attributes: attrs},
	}
	if value <= math.MaxInt64 {
		point.AsInt = strconv.FormatUint(value, 10)
	} else {
		// OTLP's integer point is signed. Preserve the magnitude if a
		// counter exceeds that range.
		double := float64(value)
		point.AsDouble = &double
	}
	return point
}

func (ts otlpTimes) gauge(name string, value int64) otlpMetric {
	return otlpMetric{Name: name, Gauge: &otlpGauge{DataPoints: []otlpNumberPoint{
		{TimeUnixNano: ts.end, AsInt: strconv.FormatInt(value, 10)},
	}}}
}

func otlpCounter(name string, points ...otlpNumberPoint) otlpMetric {
	return otlpMetric{Name: name, Sum: &otlpSum{
		DataPoints: points, AggregationTemporality: otlpCumulative, IsMonotonic: true,
	}}
}

func (reg *Registry) otlpSnapshot(start, end time.Time, version, instance string) otlpRequest {
	ts := otlpTimes{start: strconv.FormatInt(start.UnixNano(), 10), end: strconv.FormatInt(end.UnixNano(), 10)}
	uptime := end.Sub(start).Seconds()
	snapshot := []otlpMetric{
		{Name: "portwing_uptime_seconds", Unit: "s", Gauge: &otlpGauge{DataPoints: []otlpNumberPoint{
			{TimeUnixNano: ts.end, AsDouble: &uptime},
		}}},
		ts.gauge("portwing_http_requests_in_flight", reg.inFlight.Load()),
		otlpCounter("portwing_rate_limited_total", ts.counter(reg.rateLimitedTotal.Load())),
		reg.otlpDurationHistogram(ts),
		otlpCounter("portwing_audit_exports_total",
			ts.counter(reg.auditExportSuccess.Load(), otlpAttr("outcome", "success")),
			ts.counter(reg.auditExportErrors.Load(), otlpAttr("outcome", "error"))),
	}
	if points := reg.otlpRequests(ts); len(points) > 0 {
		snapshot = append(snapshot, otlpCounter("portwing_http_requests_total", points...))
	}
	if points := reg.otlpAuthFailures(ts); len(points) > 0 {
		snapshot = append(snapshot, otlpCounter("portwing_auth_failures_total", points...))
	}
	events := make([]otlpNumberPoint, 0, len(containerEventNames))
	for i, event := range containerEventNames {
		events = append(events, ts.counter(containerEventCounts[i].Load(), otlpAttr("event", event)))
	}
	snapshot = append(snapshot, otlpCounter("portwing_container_events_total", events...))

	if reg.edgeMode.Load() {
		connected := int64(0)
		if reg.controllerConnected.Load() {
			connected = 1
		}
		snapshot = append(snapshot,
			ts.gauge("portwing_edge_controller_connected", connected),
			otlpCounter("portwing_edge_reconnects_total", ts.counter(reg.reconnectsTotal.Load())),
			otlpCounter("portwing_edge_backpressure_events_total", ts.counter(reg.backpressureTotal.Load())),
			otlpCounter("portwing_edge_dropped_events_total", ts.counter(reg.droppedEventsTotal.Load())),
		)
	}

	return otlpRequest{ResourceMetrics: []otlpResourceMetrics{{
		Resource: otlpAttributes{Attributes: []otlpAttribute{
			otlpAttr("service.name", "portwing"),
			otlpAttr("service.instance.id", instance),
			otlpAttr("service.version", version),
		}},
		ScopeMetrics: []otlpScopeMetrics{{Scope: otlpScope{Name: "portwing", Version: version}, Metrics: snapshot}},
	}}}
}

func (reg *Registry) otlpRequests(ts otlpTimes) []otlpNumberPoint {
	reg.requestsMu.Lock()
	counts := maps.Clone(reg.requestsTotal)
	reg.requestsMu.Unlock()
	points := make([]otlpNumberPoint, 0, len(counts))
	for _, key := range slices.Sorted(maps.Keys(counts)) {
		method, code, _ := strings.Cut(key, "\x00")
		points = append(points, ts.counter(counts[key], otlpAttr("method", method), otlpAttr("code", code)))
	}
	return points
}

func (reg *Registry) otlpAuthFailures(ts otlpTimes) []otlpNumberPoint {
	reg.authMu.Lock()
	counts := maps.Clone(reg.authFailuresTotal)
	reg.authMu.Unlock()
	points := make([]otlpNumberPoint, 0, len(counts))
	for _, reason := range slices.Sorted(maps.Keys(counts)) {
		points = append(points, ts.counter(counts[reason], otlpAttr("reason", reason)))
	}
	return points
}

func (reg *Registry) otlpDurationHistogram(ts otlpTimes) otlpMetric {
	reg.histMu.Lock()
	buckets, count, sum := reg.histBuckets, reg.histCount, reg.histSum
	reg.histMu.Unlock()

	// Prometheus stores cumulative counts across bucket boundaries. OTLP
	// requires the count in each disjoint bucket, including the final +Inf.
	counts := make([]string, 0, numHistBuckets+1)
	var prev uint64
	for _, cumulative := range buckets {
		counts = append(counts, strconv.FormatUint(cumulative-prev, 10))
		prev = cumulative
	}
	counts = append(counts, strconv.FormatUint(count-prev, 10))

	return otlpMetric{Name: "portwing_http_request_duration_seconds", Unit: "s", Histogram: &otlpHistogram{
		AggregationTemporality: otlpCumulative,
		DataPoints: []otlpHistogramPoint{{
			StartTimeUnixNano: ts.start, TimeUnixNano: ts.end, Count: count, Sum: sum,
			BucketCounts: counts, ExplicitBounds: histogramBuckets,
		}},
	}}
}
