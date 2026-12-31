// SPDX-License-Identifier: MIT

package metrics

import (
	"encoding/json"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestOTLPSnapshot(t *testing.T) {
	t.Parallel()
	reg := NewRegistry()
	reg.IncRequest("GET", 403)
	reg.IncRequest("custom", 400)
	reg.IncAuthFailure("bad_token")
	reg.IncInFlight()
	reg.ObserveRequestDuration(0.0005)
	reg.ObserveRequestDuration(0.1)
	reg.ObserveRequestDuration(20)
	start := time.Unix(1700000000, 1)
	end := start.Add(time.Minute)
	batch := reg.otlpSnapshot(start, end, "dev", "unique")
	resource := batch.ResourceMetrics[0]
	if attrs := resource.Resource.Attributes; !reflect.DeepEqual(attrs, []otlpAttribute{
		otlpAttr("service.name", "portwing"),
		otlpAttr("service.instance.id", "unique"),
		otlpAttr("service.version", "dev"),
	}) {
		t.Fatalf("resource attributes = %+v", attrs)
	}
	metrics := make(map[string]otlpMetric)
	for _, metric := range resource.ScopeMetrics[0].Metrics {
		metrics[metric.Name] = metric
	}
	if _, exists := metrics["portwing_edge_controller_connected"]; exists {
		t.Fatal("standard-mode batch included edge metrics")
	}
	requests := metrics["portwing_http_requests_total"].Sum
	if requests == nil || !requests.IsMonotonic || requests.AggregationTemporality != 2 || len(requests.DataPoints) != 2 {
		t.Fatalf("HTTP requests = %+v", requests)
	}
	if first := requests.DataPoints[0]; first.AsInt != "1" ||
		first.StartTimeUnixNano != strconv.FormatInt(start.UnixNano(), 10) ||
		first.TimeUnixNano != strconv.FormatInt(end.UnixNano(), 10) ||
		!reflect.DeepEqual(first.Attributes, []otlpAttribute{otlpAttr("method", "GET"), otlpAttr("code", "403")}) {
		t.Fatalf("first request point = %+v", first)
	}
	if method := requests.DataPoints[1].Attributes[0].Value.StringValue; method != "OTHER" {
		t.Fatalf("unknown request method attribute = %q", method)
	}
	inFlight := metrics["portwing_http_requests_in_flight"].Gauge.DataPoints[0]
	if inFlight.AsInt != "1" || inFlight.StartTimeUnixNano != "" {
		t.Fatalf("in-flight point = %+v", inFlight)
	}
	hist := metrics["portwing_http_request_duration_seconds"].Histogram
	point := hist.DataPoints[0]
	if hist.AggregationTemporality != 2 || point.Count != 3 || point.ExplicitBounds != histogramBuckets ||
		!reflect.DeepEqual(point.BucketCounts, []string{"1", "0", "0", "0", "0", "1", "0", "0", "0", "0", "0", "0", "1"}) {
		t.Fatalf("duration histogram = %+v", hist)
	}
	reg.SetEdgeMode(true)
	reg.SetControllerConnected(true)
	reg.IncReconnect()
	data, err := json.Marshal(reg.otlpSnapshot(start, end, "dev", "unique"))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		`"name":"portwing_edge_reconnects_total","sum":`,
		`"name":"portwing_edge_controller_connected","gauge":`,
		`"timeUnixNano":"1700000060000000001","asInt":"1"`,
		`"count":"3"`,
		`"aggregationTemporality":2`,
	} {
		if !strings.Contains(string(data), want) {
			t.Errorf("wire payload missing %s", want)
		}
	}
}

func TestOTLPCounterAboveSignedRange(t *testing.T) {
	t.Parallel()
	point := (otlpTimes{}).counter(^uint64(0))
	if point.AsInt != "" || point.AsDouble == nil || *point.AsDouble <= float64(uint64(1)<<63) {
		t.Fatalf("large counter point = %+v", point)
	}
}
