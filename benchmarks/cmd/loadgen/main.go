// SPDX-License-Identifier: MIT

// loadgen hammers a Portwing HTTP endpoint at a configurable concurrency for a
// fixed duration and prints a single-line JSON summary (p50/p90/p99/max
// latency, RPS, status/error counts). It keeps one http.Client per worker so we
// measure steady-state behavior, not per-request transport setup.
//
// Two modes:
//
//	-mode req  (default) — fire request, drain body, close, repeat.
//	-mode sse            — open the endpoint, hold it open for -sse-hold, then
//	                       cancel and close. This churns Portwing's SSE
//	                       subscriber registration/teardown path (one
//	                       broadcaster + event-stream goroutine per connection),
//	                       which is the most leak-prone path in a long-lived
//	                       agent.
//
// Output is one line of JSON on stdout so the soak orchestrator can parse it
// without scraping columnar text.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"math"
	"net/http"
	"os"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"github.com/codeswhat/portwing/internal/auth"
)

type result struct {
	Scenario         string           `json:"scenario"`
	Base             string           `json:"base"`
	Method           string           `json:"method"`
	Path             string           `json:"path"`
	Mode             string           `json:"mode"`
	Concurrency      int              `json:"concurrency"`
	DurationSeconds  float64          `json:"duration_seconds"`
	TotalRequests    int64            `json:"total_requests"`
	ErrorRequests    int64            `json:"error_requests"`
	ErrorCounts      map[string]int64 `json:"error_counts,omitempty"`
	StatusCodeCounts map[int]int64    `json:"status_code_counts"`
	RPS              float64          `json:"rps"`
	LatencyP50Micros int64            `json:"latency_p50_us"`
	LatencyP90Micros int64            `json:"latency_p90_us"`
	LatencyP99Micros int64            `json:"latency_p99_us"`
	LatencyMaxMicros int64            `json:"latency_max_us"`
	// Signed breaks the run down by request class for -scenario signed.
	Signed map[string]classCounts `json:"signed,omitempty"`
}

type options struct {
	Base        string
	Method      string
	Path        string
	Auth        string
	Concurrency int
	Duration    time.Duration
	Scenario    string
	Mode        string
	SSEHold     time.Duration

	// Signed scenario (-scenario signed).
	Signer        *signedSigner
	UnsignedShare float64
	BadSigShare   float64
	stats         *signedStats
	pacer         *pacer
}

func main() {
	os.Exit(execute(os.Args[1:], os.Stdout, os.Stderr))
}

func execute(args []string, stdout, stderr io.Writer) int {
	flags := flag.NewFlagSet("loadgen", flag.ContinueOnError)
	flags.SetOutput(stderr)
	var (
		base        = flags.String("base", "http://127.0.0.1:3000", "base URL of the Portwing server")
		method      = flags.String("method", "GET", "HTTP method")
		path        = flags.String("path", "/_portwing/health", "request path")
		bearer      = flags.String("auth", "", "bearer token (sent as Authorization: Bearer …)")
		concurrency = flags.Int("concurrency", 20, "concurrent workers")
		duration    = flags.Duration("duration", 20*time.Second, "run duration")
		scenario    = flags.String("scenario", "custom", "label for this run")
		mode        = flags.String("mode", "req", "req | sse")
		sseHold     = flags.Duration("sse-hold", time.Second, "how long each sse connection is held before close")
		signingKey  = flags.String("signing-key", "", "signed scenario: path to the Ed25519 private key (PEM) to sign with")
		keyID       = flags.String("key-id", "", "signed scenario: key id the agent's authorized_keys resolves to (default: derived from the signing key)")
		unsignedPct = flags.Float64("unsigned-share", 0.10, "signed scenario: share of requests sent unsigned")
		badSigPct   = flags.Float64("bad-sig-share", 0.10, "signed scenario: share of requests sent with a corrupted signature")
		genKeypair  = flags.String("gen-keypair", "", "write a throwaway signing.pem and authorized_keys into this existing directory, print the key id, and exit")
		rate        = flags.Float64("rate", defaultSignedRate, "signed scenario: total requests per second across all workers (0 is unlimited, which overruns the agent's nonce cache)")
		max429Ratio = flags.Float64("max-429-ratio", defaultMax429Ratio, "fraction of requests allowed to be HTTP 429 (rate limited) before the run fails; 0 makes any 429 fatal, 1 never fails on 429")
	)
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	if *genKeypair != "" {
		id, err := writeKeypair(*genKeypair)
		if err != nil {
			fmt.Fprintf(stderr, "loadgen: %v\n", err)
			return 1
		}
		fmt.Fprintln(stdout, id)
		return 0
	}
	// NaN compares false against everything, so a bare range check would let
	// `-max-429-ratio NaN` through and then `ratio > NaN` would never fire.
	if math.IsNaN(*max429Ratio) || *max429Ratio < 0 || *max429Ratio > 1 {
		fmt.Fprintf(stderr, "loadgen: -max-429-ratio must be between 0 and 1, got %v\n", *max429Ratio)
		return 2
	}

	opts := options{
		Base:        *base,
		Method:      *method,
		Path:        *path,
		Auth:        *bearer,
		Concurrency: *concurrency,
		Duration:    *duration,
		Scenario:    *scenario,
		Mode:        *mode,
		SSEHold:     *sseHold,
	}
	if *scenario == scenarioSigned {
		if *mode != "req" {
			fmt.Fprintf(stderr, "loadgen: -scenario signed needs -mode req, got %q\n", *mode)
			return 2
		}
		if *signingKey == "" {
			fmt.Fprintln(stderr, "loadgen: -scenario signed needs -signing-key")
			return 2
		}
		if err := validateShares(*unsignedPct, *badSigPct); err != nil {
			fmt.Fprintf(stderr, "loadgen: %v\n", err)
			return 2
		}
		priv, err := auth.LoadPrivateKey(*signingKey)
		if err != nil {
			fmt.Fprintf(stderr, "loadgen: %v\n", err)
			return 2
		}
		signer, err := newSignedSigner(priv, *keyID)
		if err != nil {
			fmt.Fprintf(stderr, "loadgen: %v\n", err)
			return 2
		}
		opts.Signer = signer
		opts.UnsignedShare = *unsignedPct
		opts.BadSigShare = *badSigPct
		opts.stats = newSignedStats()
		if *rate < 0 || math.IsNaN(*rate) || math.IsInf(*rate, 0) {
			fmt.Fprintf(stderr, "loadgen: -rate must be a finite number >= 0, got %v\n", *rate)
			return 2
		}
		opts.pacer = newPacer(*rate)
	}
	out := run(opts)
	if opts.stats != nil {
		out.Signed = opts.stats.snapshot()
	}

	if err := json.NewEncoder(stdout).Encode(out); err != nil {
		fmt.Fprintf(stderr, "loadgen: encode: %v\n", err)
		return 1
	}
	fmt.Fprintf(stderr, "%-18s mode=%-3s conc=%-3d rps=%.0f p50=%dus p99=%dus max=%dus errs=%d\n",
		out.Scenario, out.Mode, out.Concurrency, out.RPS, out.LatencyP50Micros, out.LatencyP99Micros, out.LatencyMaxMicros, out.ErrorRequests)
	if out.Signed != nil {
		v, u, b := out.Signed[classValid], out.Signed[classUnsigned], out.Signed[classBadSig]
		fmt.Fprintf(stderr, "signed: valid total=%d 2xx=%d 401=%d 429=%d other=%d | unsigned total=%d 401=%d 429=%d other=%d | bad_sig total=%d 401=%d 429=%d other=%d\n",
			v.Total, v.Ok2xx, v.N401, v.N429, v.Other, u.Total, u.N401, u.N429, u.Ok2xx+u.Other, b.Total, b.N401, b.N429, b.Ok2xx+b.Other)
	}
	failure := resultFailure
	if out.Signed != nil {
		failure = signedFailure
	}
	if err := failure(out, *max429Ratio); err != nil {
		fmt.Fprintf(stderr, "loadgen: %v\n", err)
		return 1
	}
	return 0
}

// defaultMax429Ratio is the share of a run's requests that may come back 429
// before the run fails. The per-source-IP anti-brute-force limiter in
// internal/server/middleware.go admits two concurrent verifications, so a
// soak that drives tens of workers from 127.0.0.1 legitimately sees a small
// burst of 429s. Measured locally at concurrency=20 the rate was ~0.2% on the
// request scenarios and ~1% on the low-volume SSE scenario, so 10% leaves a
// wide margin for benign bursts while still failing a run in which the agent
// is rejecting load wholesale, which would otherwise pass the RSS check
// vacuously because almost nothing reached the handlers.
const defaultMax429Ratio = 0.10

// resultFailure decides whether a run's summary counts as a failure. Transport
// errors and any non-2xx other than 429 are always fatal. 429s are counted
// against max429Ratio: 0 makes any 429 fatal, 1 never fails on 429.
func resultFailure(out result, max429Ratio float64) error {
	if out.TotalRequests == 0 {
		return fmt.Errorf("zero requests completed")
	}
	if out.ErrorRequests > 0 {
		return fmt.Errorf("%d transport errors", out.ErrorRequests)
	}

	var failed, limited int64
	for status, count := range out.StatusCodeCounts {
		if status == http.StatusTooManyRequests {
			limited += count
			continue
		}
		if status < http.StatusOK || status >= http.StatusMultipleChoices {
			failed += count
		}
	}
	if failed > 0 {
		return fmt.Errorf("%d non-2xx responses", failed)
	}
	if limited > 0 {
		ratio := float64(limited) / float64(out.TotalRequests)
		if ratio > max429Ratio {
			return fmt.Errorf("%d of %d requests rate limited (%.1f%%), over the %.1f%% budget",
				limited, out.TotalRequests, ratio*100, max429Ratio*100)
		}
	}
	return nil
}

func run(opts options) result {
	stop := make(chan struct{})
	timer := time.AfterFunc(opts.Duration, func() { close(stop) })
	defer timer.Stop()

	transport := &http.Transport{
		MaxIdleConns:        opts.Concurrency * 2,
		MaxIdleConnsPerHost: opts.Concurrency * 2,
		IdleConnTimeout:     90 * time.Second,
	}
	defer transport.CloseIdleConnections()

	var totalReqs, totalErrs atomic.Int64
	var errorMu, statusMu, latMu sync.Mutex
	errorCounts := make(map[string]int64)
	statusCounts := make(map[int]int64)
	latencies := make([]int64, 0, 1<<16)

	recordErr := func(err error) {
		totalReqs.Add(1)
		totalErrs.Add(1)
		errorMu.Lock()
		errorCounts[err.Error()]++
		errorMu.Unlock()
	}
	recordOK := func(status int, micros int64) {
		totalReqs.Add(1)
		statusMu.Lock()
		statusCounts[status]++
		statusMu.Unlock()
		latMu.Lock()
		latencies = append(latencies, micros)
		latMu.Unlock()
	}

	var wg sync.WaitGroup
	wg.Add(opts.Concurrency)
	started := time.Now()

	for i := 0; i < opts.Concurrency; i++ {
		go func() {
			defer wg.Done()
			client := &http.Client{
				Transport: transport,
				CheckRedirect: func(*http.Request, []*http.Request) error {
					return http.ErrUseLastResponse
				},
			}
			if opts.Mode != "sse" {
				client.Timeout = 10 * time.Second
			}
			for {
				select {
				case <-stop:
					return
				default:
				}
				if opts.Mode == "sse" {
					doSSE(client, opts, recordErr, recordOK)
				} else {
					doReq(client, opts, recordErr, recordOK)
				}
			}
		}()
	}

	wg.Wait()
	elapsed := time.Since(started)

	sort.Slice(latencies, func(i, j int) bool { return latencies[i] < latencies[j] })
	pct := func(q float64) int64 {
		if len(latencies) == 0 {
			return 0
		}
		idx := int(q * float64(len(latencies)))
		if idx >= len(latencies) {
			idx = len(latencies) - 1
		}
		return latencies[idx]
	}
	var maxLat int64
	if len(latencies) > 0 {
		maxLat = latencies[len(latencies)-1]
	}

	return result{
		Scenario:         opts.Scenario,
		Base:             opts.Base,
		Method:           opts.Method,
		Path:             opts.Path,
		Mode:             opts.Mode,
		Concurrency:      opts.Concurrency,
		DurationSeconds:  elapsed.Seconds(),
		TotalRequests:    totalReqs.Load(),
		ErrorRequests:    totalErrs.Load(),
		ErrorCounts:      errorCounts,
		StatusCodeCounts: statusCounts,
		RPS:              float64(totalReqs.Load()) / elapsed.Seconds(),
		LatencyP50Micros: pct(0.50),
		LatencyP90Micros: pct(0.90),
		LatencyP99Micros: pct(0.99),
		LatencyMaxMicros: maxLat,
	}
}

func newRequest(ctx context.Context, opts options) (*http.Request, error) {
	req, err := http.NewRequestWithContext(ctx, opts.Method, opts.Base+opts.Path, nil)
	if err != nil {
		return nil, err
	}
	if opts.Auth != "" {
		req.Header.Set("Authorization", "Bearer "+opts.Auth)
	}
	return req, nil
}

func doReq(client *http.Client, opts options, recordErr func(error), recordOK func(int, int64)) {
	req, err := newRequest(context.Background(), opts)
	if err != nil {
		recordErr(err)
		return
	}
	class := ""
	opts.pacer.wait()
	if opts.Signer != nil {
		// The signed scenario never sends the bearer credential: it is the
		// signature path under test.
		req.Header.Del("Authorization")
		class = randClass(opts.UnsignedShare, opts.BadSigShare)
		if class != classUnsigned {
			if err := opts.Signer.sign(req, class == classBadSig); err != nil {
				recordErr(err)
				return
			}
		}
	}
	t0 := time.Now()
	resp, err := client.Do(req)
	micros := time.Since(t0).Microseconds()
	if err != nil {
		recordErr(err)
		return
	}
	if _, err := io.Copy(io.Discard, resp.Body); err != nil {
		_ = resp.Body.Close()
		recordErr(err)
		return
	}
	if err := resp.Body.Close(); err != nil {
		recordErr(err)
		return
	}
	if class != "" {
		opts.stats.record(class, resp.StatusCode)
	}
	recordOK(resp.StatusCode, micros)
}

// doSSE opens the endpoint, drains it until -sse-hold elapses, then cancels and
// closes — exercising connect → subscribe → teardown on every iteration.
func doSSE(client *http.Client, opts options, recordErr func(error), recordOK func(int, int64)) {
	ctx, cancel := context.WithTimeout(context.Background(), opts.SSEHold)
	defer cancel()
	req, err := newRequest(ctx, opts)
	if err != nil {
		recordErr(err)
		return
	}
	t0 := time.Now()
	resp, err := client.Do(req)
	if err != nil {
		// A deadline-exceeded here means we never got headers; count it.
		recordErr(err)
		return
	}
	status := resp.StatusCode
	// Read until the context deadline fires (server holds the stream open),
	// then close. The copy returns with a context error, which is expected.
	_, copyErr := io.Copy(io.Discard, resp.Body)
	closeErr := resp.Body.Close()
	if status >= http.StatusOK && status < http.StatusMultipleChoices && ctx.Err() == nil {
		switch {
		case copyErr != nil:
			recordErr(copyErr)
		case closeErr != nil:
			recordErr(closeErr)
		default:
			recordErr(errors.New("SSE stream closed before hold elapsed"))
		}
		return
	}
	recordOK(status, time.Since(t0).Microseconds())
}
