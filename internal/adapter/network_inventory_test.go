// SPDX-License-Identifier: MIT

package adapter

import (
	"context"
	"encoding/json"
	"slices"
	"sync/atomic"
	"testing"

	"github.com/codeswhat/portwing/internal/docker"
)

func TestBuildRuntimeDetailsNetworking(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name       string
		inspect    string
		wantNames  []string // nil means unknown
		wantParent string
	}{
		{
			name:      "several sorted",
			inspect:   `{"NetworkSettings":{"Networks":{"zeta":{},"alpha":{},"mid":{}}}}`,
			wantNames: []string{"alpha", "mid", "zeta"},
		},
		{name: "none", inspect: `{"NetworkSettings":{"Networks":{}}}`, wantNames: []string{}},
		{name: "networks null", inspect: `{"NetworkSettings":{"Networks":null}}`},
		{name: "networks missing", inspect: `{"NetworkSettings":{}}`},
		{name: "settings missing", inspect: `{}`},
		{name: "parent by id", inspect: `{"HostConfig":{"NetworkMode":"container:4f1c9a0b"}}`, wantParent: "4f1c9a0b"},
		{name: "parent by name", inspect: `{"HostConfig":{"NetworkMode":"container:vpn"}}`, wantParent: "vpn"},
		{name: "empty reference", inspect: `{"HostConfig":{"NetworkMode":"container:"}}`},
		{name: "host", inspect: `{"HostConfig":{"NetworkMode":"host"}}`},
		{name: "bridge", inspect: `{"HostConfig":{"NetworkMode":"bridge"}}`},
		{name: "none mode", inspect: `{"HostConfig":{"NetworkMode":"none"}}`},
		{name: "custom", inspect: `{"HostConfig":{"NetworkMode":"my_net"}}`},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			var inspect docker.ContainerInspect
			if err := json.Unmarshal([]byte(tt.inspect), &inspect); err != nil {
				t.Fatal(err)
			}
			details := BuildRuntimeDetails(&inspect)

			if (details.Network == nil) != (tt.wantNames == nil) {
				t.Fatalf("network = %#v, want names %#v", details.Network, tt.wantNames)
			}
			var names []string
			for _, network := range details.Network {
				names = append(names, network.Name)
			}
			if !slices.Equal(names, tt.wantNames) {
				t.Fatalf("names = %v, want %v", names, tt.wantNames)
			}
			if details.NetworkParent != tt.wantParent {
				t.Fatalf("parent = %q, want %q", details.NetworkParent, tt.wantParent)
			}
		})
	}
}

// The generic adapter serializes RuntimeDetails directly; its output must not
// gain the Drydock-only parent or an empty network array.
func TestRuntimeDetailsJSONHidesDrydockOnlyData(t *testing.T) {
	t.Parallel()

	got, err := json.Marshal(RuntimeDetails{Network: []NetworkInfo{}, NetworkParent: "vpn"})
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "{}" {
		t.Fatalf("json = %s, want {}", got)
	}
}

func networkSnapshot(networks ...string) dockerInventorySnapshot {
	snapshot := buildInventorySnapshot([]fixtureContainer{{id: "c1", image: "nginx:1.0", state: "running"}})
	settings := &docker.NetworkSettings{Networks: map[string]docker.NetworkEndpoint{}}
	for _, name := range networks {
		settings.Networks[name] = docker.NetworkEndpoint{}
	}
	snapshot.listed[0].NetworkSettings = settings
	inspect := snapshot.inspected["c1"]
	inspect.NetworkSettings = settings
	snapshot.inspected["c1"] = inspect
	return snapshot
}

func TestRefreshReportsNetworkAttachAndDetachOnce(t *testing.T) {
	t.Parallel()

	client, fixture, shutdown := newDynamicDockerClient(t)
	defer shutdown()
	var inspects atomic.Int64
	fixture.SetOnInspect(func() { inspects.Add(1) })

	manager := NewContainerManager(client, "test-agent", nil)
	fixture.Set(networkSnapshot("a", "b", "c", "d"))
	if _, err := manager.BuildInventory(context.Background()); err != nil {
		t.Fatalf("build inventory: %v", err)
	}

	steps := []struct {
		name        string
		networks    []string
		wantUpdates int
	}{
		{name: "unchanged", networks: []string{"a", "b", "c", "d"}},
		{name: "attach", networks: []string{"a", "b", "c", "d", "e"}, wantUpdates: 1},
		{name: "detach", networks: []string{"a", "b", "c", "e"}, wantUpdates: 1},
		{name: "detach all", wantUpdates: 1},
		{name: "attach again", networks: []string{"a"}, wantUpdates: 1},
	}
	for _, step := range steps {
		prior := inspects.Load()
		fixture.Set(networkSnapshot(step.networks...))
		added, updated, removed, err := manager.Refresh(context.Background())
		if err != nil {
			t.Fatalf("%s: %v", step.name, err)
		}
		if len(added) != 0 || len(removed) != 0 || len(updated) != step.wantUpdates {
			t.Fatalf("%s: added=%d updated=%d removed=%d, want %d updated",
				step.name, len(added), len(updated), len(removed), step.wantUpdates)
		}
		if got := inspects.Load() - prior; got != int64(step.wantUpdates) {
			t.Fatalf("%s: extra inspections = %d, want %d", step.name, got, step.wantUpdates)
		}
		// Repeated polls of the same state, each decoding a fresh map, must
		// neither report nor re-inspect.
		before := inspects.Load()
		for range 20 {
			if _, updated, _, err := manager.Refresh(context.Background()); err != nil || len(updated) != 0 {
				t.Fatalf("%s repeat: updated=%d err=%v", step.name, len(updated), err)
			}
		}
		if got := inspects.Load(); got != before {
			t.Fatalf("%s repeat: %d extra inspects", step.name, got-before)
		}
	}
}

func TestRefreshNetworkInspectCache(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name          string
		firstNetworks []string
		omitList      bool
		wantInspects  int64
		wantUpdates   int
	}{
		{name: "mismatched networks", firstNetworks: []string{"backend", "bridge"}, wantInspects: 2, wantUpdates: 1},
		{name: "matching networks", firstNetworks: []string{"bridge"}, wantInspects: 1},
		{name: "nil list networks", firstNetworks: []string{"backend", "bridge"}, omitList: true, wantInspects: 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			client, fixture, shutdown := newDynamicDockerClient(t)
			defer shutdown()
			var inspects atomic.Int64
			fixture.SetOnInspect(func() { inspects.Add(1) })

			first := networkSnapshot(tt.firstNetworks...)
			second := networkSnapshot("bridge")
			if tt.omitList {
				second.listed[0].NetworkSettings = &docker.NetworkSettings{}
			}
			first.listed[0].NetworkSettings = second.listed[0].NetworkSettings
			fixture.Set(first)

			manager := NewContainerManager(client, "test-agent", nil)
			added, updated, removed, err := manager.Refresh(t.Context())
			if err != nil || len(added) != 1 || len(updated) != 0 || len(removed) != 0 {
				t.Fatalf("first refresh: added=%v updated=%v removed=%v err=%v", added, updated, removed, err)
			}
			if details := added[0].Details; details == nil || !slices.EqualFunc(details.Network, tt.firstNetworks,
				func(network NetworkInfo, name string) bool { return network.Name == name }) {
				t.Fatalf("first refresh details = %+v, want networks %v", details, tt.firstNetworks)
			}
			if got := inspects.Load(); got != 1 {
				t.Fatalf("first refresh inspect count = %d, want 1", got)
			}

			fixture.Set(second)
			added, updated, removed, err = manager.Refresh(t.Context())
			if got := inspects.Load(); got != tt.wantInspects {
				t.Errorf("second refresh inspect count = %d, want %d", got, tt.wantInspects)
			}
			if err != nil || len(added) != 0 || len(removed) != 0 || len(updated) != tt.wantUpdates {
				t.Fatalf("second refresh: added=%v updated=%v removed=%v err=%v, want %d updated", added, updated, removed, err, tt.wantUpdates)
			}
			if tt.wantUpdates != 0 {
				c := updated[0]
				if c.ID != "c1" || c.Details == nil || !slices.Equal(c.Details.Network, []NetworkInfo{{Name: "bridge"}}) {
					t.Fatalf("second refresh updated %q with details %+v, want c1 with only bridge", c.ID, c.Details)
				}
			}
		})
	}
}

func TestSameNetworking(t *testing.T) {
	t.Parallel()

	net := func(parent string, names ...string) *RuntimeDetails {
		details := &RuntimeDetails{NetworkParent: parent, Network: []NetworkInfo{}}
		for _, name := range names {
			details.Network = append(details.Network, NetworkInfo{Name: name})
		}
		return details
	}
	tests := []struct {
		name string
		a, b *RuntimeDetails
		want bool
	}{
		{name: "both nil details", want: true},
		{name: "one nil details", a: net("")},
		{name: "same", a: net("", "a"), b: net("", "a"), want: true},
		{name: "renamed network", a: net("", "a"), b: net("", "b")},
		{name: "parent changed", a: net("x"), b: net("y")},
		{name: "unknown to empty", a: &RuntimeDetails{}, b: net("")},
		{
			name: "address only",
			a:    &RuntimeDetails{Network: []NetworkInfo{{Name: "a", IPAddress: "10.0.0.2"}}},
			b:    &RuntimeDetails{Network: []NetworkInfo{{Name: "a", IPAddress: "10.0.0.3"}}},
			want: true,
		},
	}
	for _, tt := range tests {
		if got := sameNetworking(tt.a, tt.b); got != tt.want {
			t.Errorf("%s: got %v, want %v", tt.name, got, tt.want)
		}
	}
}

func TestContainerChangeSignalNetworks(t *testing.T) {
	t.Parallel()

	signal := func(settings *docker.NetworkSettings) string {
		return containerChangeSignal(&docker.ContainerJSON{NetworkSettings: settings})
	}
	with := func(names ...string) *docker.NetworkSettings {
		settings := &docker.NetworkSettings{Networks: map[string]docker.NetworkEndpoint{}}
		for _, name := range names {
			settings.Networks[name] = docker.NetworkEndpoint{}
		}
		return settings
	}

	want := signal(with("a", "b", "c", "d", "e"))
	for range 50 {
		if got := signal(with("e", "d", "c", "b", "a")); got != want {
			t.Fatalf("signal depends on map order: %q != %q", got, want)
		}
	}
	distinct := []string{
		signal(nil), signal(with()), signal(with("a", "b")), signal(with("a,b")),
		signal(with(`a","b`)), signal(with("?")),
	}
	for i := range distinct {
		if slices.Index(distinct, distinct[i]) != i {
			t.Fatalf("signal %d collides: %q", i, distinct[i])
		}
	}
}
