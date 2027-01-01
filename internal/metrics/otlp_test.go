// SPDX-License-Identifier: MIT

package metrics

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

func TestPostOTLP(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name     string
		status   int
		response string
		err      string
	}{
		{name: "success", status: http.StatusOK, response: `{}`},
		{name: "no rejected points", status: http.StatusOK, response: `{"partialSuccess":{"rejectedDataPoints":"0"}}`},
		{name: "partial success", status: http.StatusOK, response: `{"partialSuccess":{"rejectedDataPoints":"3"}}`, err: "rejected some"},
		{name: "collector warning", status: http.StatusOK, response: `{"partialSuccess":{"errorMessage":"remote diagnostic"}}`, err: "OTLP warning"},
		{name: "invalid response", status: http.StatusOK, response: "html", err: "invalid OTLP JSON"},
		{name: "oversized response", status: http.StatusOK, response: strings.Repeat(" ", otlpResponseLimit+1), err: "bounded collector response"},
		{name: "outage", status: http.StatusServiceUnavailable, response: "remote diagnostic", err: "HTTP 503"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			reqs := make(chan otlpRequest, 1)
			srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				if req.Method != http.MethodPost || req.URL.Path != "/v1/metrics" ||
					req.Header.Get("Content-Type") != "application/json" {
					t.Errorf("unexpected %s %s with Content-Type %q", req.Method, req.URL.Path, req.Header.Get("Content-Type"))
				}
				var batch otlpRequest
				if err := json.NewDecoder(req.Body).Decode(&batch); err != nil {
					t.Errorf("decode batch: %v", err)
				}
				reqs <- batch
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, tc.response)
			}))
			defer srv.Close()
			client := trustedCollectorClient(t, srv)
			reg := NewRegistry()
			err := postOTLP(t.Context(), client, srv.URL+"/v1/metrics", reg.otlpSnapshot(time.Now(), time.Now(), "1.13.0", "test"))
			if (tc.err == "" && err != nil) || (tc.err != "" && (err == nil || !strings.Contains(err.Error(), tc.err))) {
				t.Fatalf("error = %v, want %q", err, tc.err)
			}
			if err != nil && strings.Contains(err.Error(), "remote diagnostic") {
				t.Fatalf("error included remote text: %v", err)
			}
			select {
			case got := <-reqs:
				if len(got.ResourceMetrics) != 1 {
					t.Fatalf("resource metrics = %+v", got)
				}
			default:
				t.Fatal("collector received no request")
			}
		})
	}
}

func trustedCollectorClient(t *testing.T, srv *httptest.Server) *http.Client {
	t.Helper()
	client := newOTLPClient()
	t.Cleanup(client.CloseIdleConnections)
	pool := x509.NewCertPool()
	pool.AddCert(srv.Certificate())
	client.Transport.(*http.Transport).TLSClientConfig.RootCAs = pool
	return client
}

func TestPostOTLPRefusesPlaintext(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		t.Error("export reached a plaintext collector")
	}))
	defer srv.Close()
	client := newOTLPClient()
	defer client.CloseIdleConnections()
	err := postOTLP(t.Context(), client, srv.URL, otlpRequest{})
	if err == nil || !strings.Contains(err.Error(), "invalid HTTPS metrics endpoint") {
		t.Fatalf("error = %v, want HTTPS endpoint refusal", err)
	}
}

func TestPostOTLPVerifiesTLS(t *testing.T) {
	t.Parallel()
	srv := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		t.Error("export reached a collector with an untrusted certificate")
	}))
	defer srv.Close()
	client := newOTLPClient()
	defer client.CloseIdleConnections()
	err := postOTLP(t.Context(), client, srv.URL, otlpRequest{})
	if err == nil || !strings.Contains(err.Error(), "certificate verification failed") {
		t.Fatalf("error = %v, want certificate verification failure", err)
	}
}

func TestPostOTLPRefusesRedirect(t *testing.T) {
	t.Parallel()
	var redirected atomic.Bool
	destination := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		redirected.Store(true)
	}))
	defer destination.Close()
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		http.Redirect(w, req, destination.URL, http.StatusTemporaryRedirect)
	}))
	defer srv.Close()
	err := postOTLP(t.Context(), trustedCollectorClient(t, srv), srv.URL, otlpRequest{})
	if err == nil || !strings.Contains(err.Error(), "HTTP 307") || redirected.Load() {
		t.Fatalf("error = %v, followed redirect = %t", err, redirected.Load())
	}
}

func TestPostOTLPCancelsInFlight(t *testing.T) {
	t.Parallel()
	received := make(chan struct{})
	srv := httptest.NewTLSServer(http.HandlerFunc(func(_ http.ResponseWriter, req *http.Request) {
		_, _ = io.Copy(io.Discard, req.Body)
		close(received)
		<-req.Context().Done()
	}))
	defer srv.Close()
	client := trustedCollectorClient(t, srv)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- postOTLP(ctx, client, srv.URL, otlpRequest{}) }()
	select {
	case <-received:
	case <-time.After(otlpTimeout):
		t.Fatal("collector did not receive request")
	}
	cancel()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("canceled request succeeded")
		}
	case <-time.After(time.Second):
		t.Fatal("request did not exit on cancellation")
	}
}

func TestRunOTLPTakesFreshSnapshots(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		reg := NewRegistry()
		start := time.Now().Add(-time.Minute)
		record := func() { reg.IncRequest("GET", 200); reg.ObserveRequestDuration(0.25) }
		record()
		var batches []otlpResourceMetrics
		reg.runOTLP(ctx, start, "dev", func(_ context.Context, batch otlpRequest) error {
			batches = append(batches, batch.ResourceMetrics[0])
			if len(batches) == 1 {
				record()
				return errors.New("collector unavailable")
			}
			cancel()
			return nil
		})
		if len(batches) != 2 || !reflect.DeepEqual(batches[0].Resource, batches[1].Resource) {
			t.Fatal("expected two attempts with the same resource")
		}
		for i, batch := range batches {
			byName := map[string]otlpMetric{}
			for _, m := range batch.ScopeMetrics[0].Metrics {
				byName[m.Name] = m
			}
			requests := byName["portwing_http_requests_total"].Sum.DataPoints[0]
			duration := byName["portwing_http_request_duration_seconds"].Histogram.DataPoints[0]
			wantStart := strconv.FormatInt(start.UnixNano(), 10)
			wantEnd := strconv.FormatInt(start.Add(time.Duration(i+1)*time.Minute).UnixNano(), 10)
			if requests.AsInt != strconv.Itoa(i+1) || duration.Count != uint64(i+1) || duration.Sum != float64(i+1)*0.25 ||
				requests.StartTimeUnixNano != wantStart || duration.StartTimeUnixNano != wantStart || requests.TimeUnixNano != wantEnd || duration.TimeUnixNano != wantEnd {
				t.Fatalf("attempt %d: requests=%+v duration=%+v", i+1, requests, duration)
			}
		}
	})
}

func TestPostOTLPRejectsUnencodableBatch(t *testing.T) {
	t.Parallel()
	batch := otlpRequest{ResourceMetrics: []otlpResourceMetrics{{
		ScopeMetrics: []otlpScopeMetrics{{
			Metrics: []otlpMetric{{
				Gauge: &otlpGauge{DataPoints: []otlpNumberPoint{{AsDouble: new(math.NaN())}}},
			}},
		}},
	}}}
	err := postOTLP(t.Context(), nil, "https://unused.invalid", batch)
	var unsupported *json.UnsupportedValueError
	if !errors.As(err, &unsupported) {
		t.Fatalf("error = %v, want JSON unsupported value error", err)
	}
}

func TestPostOTLPReportsExpiredDeadline(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithDeadline(t.Context(), time.Now().Add(-time.Second))
	defer cancel()
	client := newOTLPClient()
	defer client.CloseIdleConnections()
	err := postOTLP(ctx, client, "https://unused.invalid", otlpRequest{})
	if err == nil || err.Error() != "collector request timed out" {
		t.Fatalf("error = %v, want sanitized collector timeout", err)
	}
}

func TestStartOTLPAttemptsExportImmediately(t *testing.T) {
	t.Parallel()
	handshake := make(chan struct{}, 1)
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		t.Error("export reached a collector with an untrusted certificate")
	}))
	srv.TLS = &tls.Config{
		GetConfigForClient: func(*tls.ClientHelloInfo) (*tls.Config, error) {
			handshake <- struct{}{}
			return nil, nil
		},
	}
	srv.StartTLS()
	defer srv.Close()
	stop := StartOTLP(t.Context(), srv.URL, time.Now(), "dev", NewRegistry())
	defer stop()
	select {
	case <-handshake:
	case <-time.After(otlpTimeout):
		t.Fatal("exporter did not connect to the collector")
	}
}

func TestStartOTLPJoinsOnShutdown(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	stop := StartOTLP(ctx, "https://unused.invalid", time.Now(), "dev", NewRegistry())
	stop()
	stop()
}
