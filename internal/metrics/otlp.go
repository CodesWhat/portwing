// SPDX-License-Identifier: MIT

package metrics

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"time"

	"github.com/google/uuid"
)

const (
	otlpInterval      = time.Minute
	otlpTimeout       = 5 * time.Second
	otlpResponseLimit = 64 << 10
)

// StartOTLP starts one exporter and returns a function that cancels and joins
// it. Use a validated HTTPS endpoint. Each attempt takes a fresh cumulative
// snapshot. An outage cannot accumulate pending exports or delay a handler.
func StartOTLP(ctx context.Context, endpoint string, start time.Time, version string, reg *Registry) func() {
	ctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		client := newOTLPClient()
		defer client.CloseIdleConnections()
		reg.runOTLP(ctx, start, version, func(ctx context.Context, batch otlpRequest) error {
			return postOTLP(ctx, client, endpoint, batch)
		})
	}()
	return func() {
		cancel()
		<-done
	}
}

func newOTLPClient() *http.Client {
	return &http.Client{
		Timeout: otlpTimeout,
		Transport: &http.Transport{
			DialContext:            (&net.Dialer{Timeout: otlpTimeout}).DialContext,
			TLSClientConfig:        &tls.Config{MinVersion: tls.VersionTLS12},
			ForceAttemptHTTP2:      true,
			MaxConnsPerHost:        1,
			MaxResponseHeaderBytes: otlpResponseLimit,
			IdleConnTimeout:        90 * time.Second,
		},
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

func (reg *Registry) runOTLP(ctx context.Context, start time.Time, version string, export func(context.Context, otlpRequest) error) {
	instance := uuid.NewString()
	tick := time.NewTicker(otlpInterval)
	defer tick.Stop()
	for ctx.Err() == nil {
		batch := reg.otlpSnapshot(start, time.Now(), version, instance)
		if err := export(ctx, batch); err != nil && ctx.Err() == nil {
			slog.Warn("OTLP metrics export failed", "error", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

func postOTLP(ctx context.Context, client *http.Client, endpoint string, batch otlpRequest) error {
	data, err := json.Marshal(batch)
	if err != nil {
		return fmt.Errorf("encoding metrics: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(data))
	if err != nil || req.URL.Scheme != "https" {
		return errors.New("invalid HTTPS metrics endpoint")
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		// net/http includes the full collector URL in its error. Keep the
		// failure class and leave URL and server-supplied text out of logs.
		var certErr *tls.CertificateVerificationError
		switch {
		case errors.As(err, &certErr):
			return errors.New("collector certificate verification failed")
		case errors.Is(err, context.DeadlineExceeded):
			return errors.New("collector request timed out")
		default:
			return errors.New("collector request failed")
		}
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("collector returned HTTP %d", resp.StatusCode)
	}

	body, err := io.ReadAll(io.LimitReader(resp.Body, otlpResponseLimit+1))
	if err != nil || len(body) > otlpResponseLimit {
		return errors.New("could not read bounded collector response")
	}
	var result struct {
		PartialSuccess struct {
			RejectedDataPoints json.Number
			ErrorMessage       string
		}
	}
	if err := json.Unmarshal(body, &result); err != nil {
		return errors.New("collector returned invalid OTLP JSON")
	}
	if rejected := result.PartialSuccess.RejectedDataPoints; rejected != "" && rejected != "0" {
		return errors.New("collector rejected some metric data points")
	}
	if result.PartialSuccess.ErrorMessage != "" {
		return errors.New("collector reported an OTLP warning")
	}
	return nil
}
