// SPDX-License-Identifier: MIT

package ops

import (
	"context"
	"strings"
	"sync"
	"testing"

	"github.com/codeswhat/portwing/internal/config"
	"github.com/codeswhat/portwing/internal/docker"
	"github.com/codeswhat/portwing/internal/metrics"
)

type stubDocker struct{}

func (stubDocker) ListContainers(context.Context, bool) ([]docker.ContainerJSON, error) {
	return nil, nil
}

func (stubDocker) ContainerStats(context.Context, string) (*docker.ContainerStatsResponse, error) {
	return nil, nil
}

func TestContainerMetricsBuildsOnceUnderConcurrency(t *testing.T) {
	var m ContainerMetrics
	var mu sync.Mutex
	calls := 0
	resolve := func() metrics.DockerMetricsClient {
		mu.Lock()
		calls++
		mu.Unlock()
		return stubDocker{}
	}
	got := make([]*metrics.ContainerCollector, 16)
	var wg sync.WaitGroup
	for i := range got {
		wg.Add(1)
		go func() {
			defer wg.Done()
			got[i] = m.Get(resolve)
		}()
	}
	wg.Wait()
	if calls != 1 {
		t.Fatalf("resolve ran %d times, want 1", calls)
	}
	if got[0] == nil {
		t.Fatal("collector is nil, want one built from the client")
	}
	for i, c := range got {
		if c != got[0] {
			t.Fatalf("scrape %d got a different collector", i)
		}
	}
}

func TestContainerMetricsNilClientStaysNil(t *testing.T) {
	var m ContainerMetrics
	calls := 0
	resolve := func() metrics.DockerMetricsClient {
		calls++
		return nil
	}
	first := m.Get(resolve)
	second := m.Get(resolve)
	if first != nil || second != nil {
		t.Fatal("collector built from a nil client")
	}
	if calls != 1 {
		t.Fatalf("resolve ran %d times, want 1: a nil result is final", calls)
	}
}

func TestParseAllowlistsStrict(t *testing.T) {
	cfg := &config.Config{
		AllowedCIDRs:   []string{"10.0.0.0/8"},
		AllowedOrigins: []string{"https://ui.example"},
		AllowedHosts:   []string{"portwing.example"},
	}
	l, err := ParseAllowlists(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if l.Sources == nil || l.Origins == nil || l.Hosts == nil {
		t.Fatalf("allowlists = %+v, want all three parsed", l)
	}
	if !l.Hosts.Admits("portwing.example") {
		t.Error("configured host not admitted")
	}

	for name, tc := range map[string]struct {
		cfg  config.Config
		want string
	}{
		"cidrs":   {config.Config{AllowedCIDRs: []string{"nope"}}, "parsing ALLOWED_CIDRS: "},
		"origins": {config.Config{AllowedOrigins: []string{"nope"}}, "parsing ALLOWED_ORIGINS: "},
		"hosts":   {config.Config{AllowedHosts: []string{"bad host"}}, "parsing ALLOWED_HOSTS: "},
	} {
		if _, err := ParseAllowlists(&tc.cfg); err == nil || !strings.HasPrefix(err.Error(), tc.want) {
			t.Errorf("%s: err = %v, want prefix %q", name, err, tc.want)
		}
	}
}

func TestParseListenerAllowlistsFallsBackToEmpty(t *testing.T) {
	l := ParseListenerAllowlists(&config.Config{
		AllowedOrigins: []string{"nope"},
		AllowedHosts:   []string{"bad host"},
	})
	if l.Sources != nil {
		t.Error("listener allowlists carry a source restriction")
	}
	if l.Origins == nil || l.Hosts == nil {
		t.Fatalf("allowlists = %+v, want empty fallbacks", l)
	}
	good := ParseListenerAllowlists(&config.Config{AllowedHosts: []string{"portwing.example"}})
	if !good.Hosts.Admits("portwing.example") {
		t.Error("configured host not admitted")
	}
}
