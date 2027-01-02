// SPDX-License-Identifier: MIT

package adapter

import (
	"cmp"
	"context"
	"fmt"
	"log/slog"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/codeswhat/portwing/internal/docker"
)

const maxHealthMarks = 4096

// cachedContainer pairs a built Container with the signal that produced it.
type cachedContainer struct {
	container Container
	signal    string
	// healthMark captures the container's health mark and the reset floor
	// before the inspect that built this entry started.
	healthMark uint64
}

// ContainerManager maintains an inventory of Docker containers and computes
// diffs between snapshots. A LabelParser is injected to allow adapter-specific
// label extraction.
type ContainerManager struct {
	dockerClient *docker.Client
	agentName    string
	labelParser  LabelParser
	// opSem serializes whole inventory operations (BuildInventory and
	// Refresh), each from its snapshot through its commit and notification.
	// Without it a slow initial build could overwrite a newer refresh. Readers
	// (GetContainers, GetContainer) never take it, so requests are still served
	// from the last committed inventory while an operation runs.
	opSem        chan struct{}
	containersMu sync.RWMutex
	containers   map[string]Container // keyed by container ID
	cacheMu      sync.Mutex
	inspectCache map[string]cachedContainer // keyed by container ID
	// hintMu is a leaf lock: it may be taken while cacheMu is held, and
	// nothing is taken while it is held. cacheMu is held across inspects, so
	// NoteHealthEvent must never take it.
	hintMu      sync.Mutex
	healthSeq   uint64
	healthReset uint64            // minimum cache mark after an overflow
	healthMarks map[string]uint64 // keyed by container ID
}

// NewContainerManager creates a ContainerManager. If labelParser is nil, a
// default no-op parser is used.
func NewContainerManager(dockerClient *docker.Client, agentName string, labelParser LabelParser) *ContainerManager {
	if labelParser == nil {
		labelParser = func(labels map[string]string) LabelResult {
			return LabelResult{}
		}
	}
	return &ContainerManager{
		dockerClient: dockerClient,
		agentName:    agentName,
		labelParser:  labelParser,
		opSem:        make(chan struct{}, 1),
		containers:   make(map[string]Container),
		inspectCache: make(map[string]cachedContainer),
		healthMarks:  make(map[string]uint64),
	}
}

// acquireOp takes the inventory operation slot, or returns ctx's error if the
// context ends first. The caller must call releaseOp exactly once on success.
func (m *ContainerManager) acquireOp(ctx context.Context) error {
	select {
	case m.opSem <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (m *ContainerManager) releaseOp() { <-m.opSem }

// NoteHealthEvent records a Docker health event and reports whether the
// inventory is worth refreshing early. It never waits on Docker or on an
// inventory operation, so the event loop can call it.
//
// A health event always marks the container's cached inspect stale: the list
// Status text that otherwise invalidates the cache doesn't carry health on
// every engine. The refresh is skipped only when the event names the health
// the inventory already holds and no inventory operation is running. One that
// is running may have inspected the container before this change and not have
// committed yet, so comparing against the old inventory would lose the second
// half of a quick unhealthy-healthy flap.
func (m *ContainerManager) NoteHealthEvent(event docker.DockerEvent) bool {
	health, ok := event.Health()
	id := event.ContainerID()
	if !ok || id == "" {
		return false
	}

	m.hintMu.Lock()
	m.healthSeq++
	if len(m.healthMarks) == maxHealthMarks && m.healthMarks[id] == 0 {
		clear(m.healthMarks)
		m.healthReset = m.healthSeq
	}
	m.healthMarks[id] = m.healthSeq
	m.hintMu.Unlock()

	// The slot is checked before the inventory is read: an operation holds it
	// until it has committed, so a free slot means the read below sees the
	// result of every inspect made before this event.
	if health == "" || len(m.opSem) != 0 {
		return true
	}
	current, known := m.GetContainer(id)
	return !known || containerHealth(*current) != health
}

func (m *ContainerManager) healthMark(id string) uint64 {
	m.hintMu.Lock()
	defer m.hintMu.Unlock()
	return max(m.healthMarks[id], m.healthReset)
}

// BuildInventory lists all containers, inspects each one, builds Container
// structs, and stores them for later diffing.
func (m *ContainerManager) BuildInventory(ctx context.Context) ([]Container, error) {
	return m.BuildInventoryThen(ctx, nil)
}

// BuildInventoryThen is BuildInventory that also calls then with the built
// containers before the inventory operation slot is released. A refresh can't
// start until then returns, so whatever then sends (the initial container
// sync) goes out ahead of every diff computed against the inventory it
// committed. then may be nil and is not called on error.
func (m *ContainerManager) BuildInventoryThen(ctx context.Context, then func([]Container)) ([]Container, error) {
	if err := m.acquireOp(ctx); err != nil {
		return nil, fmt.Errorf("waiting for inventory: %w", err)
	}
	defer m.releaseOp()

	containers, err := m.buildInventoryLocked(ctx)
	if err == nil && then != nil {
		then(containers)
	}
	return containers, err
}

func (m *ContainerManager) buildInventoryLocked(ctx context.Context) ([]Container, error) {
	listed, err := m.dockerClient.ListContainers(ctx, true)
	if err != nil {
		return nil, fmt.Errorf("listing containers: %w", err)
	}

	containers := make([]Container, 0, len(listed))
	newMap := make(map[string]Container, len(listed))

	cache := make(map[string]cachedContainer, len(listed))
	for _, entry := range listed {
		mark := m.healthMark(entry.ID)
		inspect, err := m.dockerClient.InspectContainer(ctx, entry.ID)
		if err != nil {
			slog.Warn("failed to inspect container", "id", entry.ID, "error", err)
			continue
		}

		c := m.toContainer(inspect, &entry)
		cacheInspection(cache, &entry, inspect, c, containerChangeSignal(&entry), mark)
		containers = append(containers, c)
		newMap[c.ID] = c
	}

	m.cacheMu.Lock()
	m.inspectCache = cache
	m.cacheMu.Unlock()
	m.containersMu.Lock()
	m.containers = newMap
	m.containersMu.Unlock()
	return containers, nil
}

func cacheInspection(cache map[string]cachedContainer, entry *docker.ContainerJSON, inspect *docker.ContainerInspect, c Container, signal string, mark uint64) {
	listedSettings := entry.NetworkSettings
	if listedSettings != nil && listedSettings.Networks != nil &&
		networkSignal(listedSettings) != networkSignal(inspect.NetworkSettings) {
		// An unchanged list on the next poll still needs a fresh inspect.
		delete(cache, entry.ID)
	} else {
		cache[entry.ID] = cachedContainer{container: c, signal: signal, healthMark: mark}
	}
}

// GetContainers returns the current inventory as a slice.
func (m *ContainerManager) GetContainers() []Container {
	m.containersMu.RLock()
	defer m.containersMu.RUnlock()

	result := make([]Container, 0, len(m.containers))
	for _, c := range m.containers {
		result = append(result, c)
	}
	return result
}

// GetContainer returns a single container by ID.
func (m *ContainerManager) GetContainer(id string) (*Container, bool) {
	m.containersMu.RLock()
	defer m.containersMu.RUnlock()

	c, ok := m.containers[id]
	if !ok {
		return nil, false
	}
	return &c, true
}

// Refresh rebuilds the inventory and computes the diff against the previous
// snapshot. Returns added, updated, and removed containers.
func (m *ContainerManager) Refresh(ctx context.Context) (added, updated, removed []Container, err error) {
	return m.RefreshThen(ctx, nil)
}

// RefreshThen is Refresh that also calls then with the diff before the
// inventory operation slot is released, the same way BuildInventoryThen does
// for the initial sync. A build waiting for the slot can't commit and send its
// newer snapshot until then returns, so a diff computed against the older
// inventory never lands after that snapshot. then may wait for an independent
// transport writer as long as cancellation of ctx releases the wait. It must
// never acquire the slot again or wait on another operation that needs it.
// then may be nil and is not called on error.
func (m *ContainerManager) RefreshThen(ctx context.Context, then func(added, updated, removed []Container)) (added, updated, removed []Container, err error) {
	added, updated, removed, _, err = m.refreshThen(ctx, then)
	return added, updated, removed, err
}

// RefreshForPoll publishes the committed diff before asking the poller to
// retry any failed inspect for which a health mark is still pending.
func (m *ContainerManager) RefreshForPoll(ctx context.Context, notify func(added, updated, removed []Container)) error {
	_, _, _, retry, err := m.refreshThen(ctx, notify)
	if retry {
		return ErrHealthInspectPending
	}
	return err
}

func (m *ContainerManager) refreshThen(ctx context.Context, then func(added, updated, removed []Container)) (added, updated, removed []Container, retry bool, err error) {
	if err := m.acquireOp(ctx); err != nil {
		return nil, nil, nil, false, fmt.Errorf("waiting for inventory: %w", err)
	}
	defer m.releaseOp()

	added, updated, removed, retry, err = m.refreshLocked(ctx)
	if err == nil && then != nil {
		then(added, updated, removed)
	}
	return added, updated, removed, retry, err
}

func (m *ContainerManager) refreshLocked(ctx context.Context) (added, updated, removed []Container, retry bool, err error) {

	oldMap := m.snapshotContainers()

	listed, err := m.dockerClient.ListContainers(ctx, true)
	if err != nil {
		return nil, nil, nil, false, fmt.Errorf("listing containers: %w", err)
	}

	newMap := make(map[string]Container, len(listed))
	var uninspected map[string]struct{}

	m.cacheMu.Lock()
	for _, entry := range listed {
		signal := containerChangeSignal(&entry)

		// Read before the inspect, so an event that lands while the inspect
		// is running leaves the entry it produces stale.
		mark := m.healthMark(entry.ID)
		cached, hit := m.inspectCache[entry.ID]

		if hit && cached.signal == signal && cached.healthMark == mark {
			c := cached.container
			newMap[c.ID] = c
			continue
		}

		inspect, err := m.dockerClient.InspectContainer(ctx, entry.ID)
		if err != nil {
			retry = retry || mark > cached.healthMark
			// The daemon still listed this container, so a failed inspect
			// is a failure to re-read it, not evidence that it is gone.
			// Dropping it here would report it removed and pull it out of
			// the served inventory until some later poll happened to
			// succeed, so serve the last known build instead. The cache
			// entry is deliberately left holding its old signal: the next
			// poll then misses again and retries the inspect.
			last, known := m.lastKnownContainer(entry.ID, oldMap)
			if !known {
				// Keep marks for listed containers even when there is
				// no prior inventory entry to carry forward.
				if uninspected == nil {
					uninspected = make(map[string]struct{})
				}
				uninspected[entry.ID] = struct{}{}
				slog.Warn("failed to inspect container during refresh", "id", entry.ID, "error", err)
				continue
			}
			slog.Warn(
				"failed to inspect container during refresh, keeping last known entry",
				"id", entry.ID,
				"error", err,
			)
			newMap[last.ID] = last
			continue
		}

		c := m.toContainer(inspect, &entry)
		cacheInspection(m.inspectCache, &entry, inspect, c, signal, mark)
		newMap[c.ID] = c
	}

	// Evict stale cache entries.
	for id := range m.inspectCache {
		if _, ok := newMap[id]; !ok {
			delete(m.inspectCache, id)
		}
	}
	m.hintMu.Lock()
	for id := range m.healthMarks {
		_, known := newMap[id]
		_, failed := uninspected[id]
		if !known && !failed {
			delete(m.healthMarks, id)
		}
	}
	m.hintMu.Unlock()
	m.cacheMu.Unlock()

	for id, c := range newMap {
		if old, exists := oldMap[id]; exists {
			if old.Name != c.Name || old.Status != c.Status || containerHealth(old) != containerHealth(c) ||
				!sameNetworking(old.Details, c.Details) {
				updated = append(updated, c)
			}
		} else {
			added = append(added, c)
		}
	}

	for id, old := range oldMap {
		if _, exists := newMap[id]; !exists {
			removed = append(removed, old)
		}
	}

	m.containersMu.Lock()
	m.containers = newMap
	m.containersMu.Unlock()
	return added, updated, removed, retry, nil
}

// containerChangeSignal fingerprints a listed container so Refresh can tell
// whether its cached inspect result is still current. It covers every mutable
// field the list endpoint reports that the built Container depends on.
//
// Names is in there because `docker rename` changes nothing else: State and
// ImageID are untouched and Status is a humanised age ("Exited (0) 2 months
// ago"), which for a stopped container can go a month without ticking over.
// A rename would otherwise keep serving the old name until something
// unrelated happened to invalidate the entry. Container names cannot contain
// "|" or ",", so joining them can't collide with a different name set.
//
// Network names are in there because `docker network connect` and `disconnect`
// change nothing else. They are quoted, so no name can collide with another set,
// and a list entry without the field stays distinct from one with no networks.
func containerChangeSignal(entry *docker.ContainerJSON) string {
	names := slices.Clone(entry.Names)
	slices.Sort(names)
	return entry.State + "|" + entry.Status + "|" + entry.ImageID + "|" +
		strings.Join(names, ",") + "|" + networkSignal(entry.NetworkSettings)
}

func networkSignal(settings *docker.NetworkSettings) string {
	if settings == nil || settings.Networks == nil {
		return "?"
	}
	names := make([]string, 0, len(settings.Networks))
	for name := range settings.Networks {
		names = append(names, strconv.Quote(name))
	}
	slices.Sort(names)
	return strings.Join(names, ",")
}

// sameNetworking reports whether two builds of a container have the same network
// names and namespace parent. Addresses are not compared. An unknown network
// list (nil) differs from an empty one.
func sameNetworking(a, b *RuntimeDetails) bool {
	if a == nil || b == nil {
		return a == b
	}
	return a.NetworkParent == b.NetworkParent &&
		(a.Network == nil) == (b.Network == nil) &&
		slices.EqualFunc(a.Network, b.Network, func(x, y NetworkInfo) bool { return x.Name == y.Name })
}

// lastKnownContainer returns the most recent successful build of a container:
// its inspect-cache entry if one survives, otherwise its entry in the previous
// inventory snapshot. The cache is empty until the first Refresh populates it,
// so the snapshot covers containers that BuildInventory produced. Callers must
// hold cacheMu.
func (m *ContainerManager) lastKnownContainer(id string, previous map[string]Container) (Container, bool) {
	if cached, ok := m.inspectCache[id]; ok {
		return cached.container, true
	}
	c, ok := previous[id]
	return c, ok
}

func containerHealth(container Container) string {
	if container.Details == nil {
		return ""
	}
	return container.Details.Health
}

// snapshotContainers returns a copy of the current container map.
func (m *ContainerManager) snapshotContainers() map[string]Container {
	m.containersMu.RLock()
	defer m.containersMu.RUnlock()

	snapshot := make(map[string]Container, len(m.containers))
	for id, c := range m.containers {
		snapshot[id] = c
	}
	return snapshot
}

// toContainer converts Docker inspect and list results into a Container.
func (m *ContainerManager) toContainer(inspect *docker.ContainerInspect, listEntry *docker.ContainerJSON) Container {
	labels := inspect.Config.Labels
	if labels == nil {
		labels = listEntry.Labels
	}
	if labels == nil {
		labels = make(map[string]string)
	}

	lr := m.labelParser(labels)

	// Use the container name from inspect, stripping leading slash.
	name := strings.TrimPrefix(inspect.Name, "/")
	if lr.DisplayName == "" {
		lr.DisplayName = name
	}
	if lr.Watcher == "" {
		lr.Watcher = "docker"
	}

	registry, imageName, tag := ParseImageRef(inspect.Config.Image)

	c := Container{
		ID:          inspect.ID,
		Name:        name,
		DisplayName: lr.DisplayName,
		DisplayIcon: lr.DisplayIcon,
		Status:      ContainerStatus(&inspect.State),
		Watcher:     lr.Watcher,
		Agent:       m.agentName,

		Image: ContainerImage{
			ID:       listEntry.ImageID,
			Registry: registry,
			Name:     imageName,
			Tag:      tag,
			Created:  inspect.Created,
		},

		UpdateAvailable: false,
		UpdateKind:      UpdateKindUnknown,

		IncludeTags:   lr.IncludeTags,
		ExcludeTags:   lr.ExcludeTags,
		TransformTags: lr.TransformTags,

		Labels:  labels,
		Details: BuildRuntimeDetails(inspect),
	}

	return c
}

// ParseImageRef parses a Docker image reference into registry, name, and tag.
// Examples:
//
//	"registry.example.com/org/image:tag" -> ("registry.example.com", "org/image", "tag")
//	"nginx:latest"                       -> ("docker.io", "nginx", "latest")
//	"nginx"                              -> ("docker.io", "nginx", "latest")
//	"ghcr.io/owner/repo:v1.2"           -> ("ghcr.io", "owner/repo", "v1.2")
func ParseImageRef(imageRef string) (registry, name, tag string) {
	tag = "latest"

	// A digest pins the image but is not part of its repository or tag.
	ref, _, _ := strings.Cut(imageRef, "@")
	// Split off the tag after removing the digest's own colon.
	if idx := strings.LastIndex(ref, ":"); idx != -1 {
		// Make sure this colon is not part of a registry port by checking
		// if the part after the colon contains a slash (which would mean
		// it's a port:path, not name:tag).
		// Also skip empty candidates (e.g. input ":") to preserve the
		// default "latest" tag.
		candidate := ref[idx+1:]
		if candidate != "" && !strings.Contains(candidate, "/") {
			tag = candidate
			ref = ref[:idx]
		}
	}

	// Determine if the first component is a registry (contains a dot or
	// colon, or is "localhost").
	parts := strings.SplitN(ref, "/", 2)
	if len(parts) == 1 {
		// Simple name like "nginx".
		return "docker.io", ref, tag
	}

	firstPart := parts[0]
	if strings.Contains(firstPart, ".") || strings.Contains(firstPart, ":") || firstPart == "localhost" {
		registry = firstPart
		name = parts[1]
	} else {
		registry = "docker.io"
		name = ref
	}

	return registry, name, tag
}

// buildPortMappings converts an inspect Ports map into a sorted slice. Keys
// that don't parse are skipped, and a port with no usable host binding is
// reported as exposed but unpublished.
func buildPortMappings(ports map[string][]docker.InspectPortBinding) []PortMapping {
	var out []PortMapping
	for key, bindings := range ports {
		portStr, proto, hasProto := strings.Cut(key, "/")
		if !hasProto || proto == "" {
			proto = "tcp"
		}
		cp, err := strconv.ParseUint(portStr, 10, 16)
		if err != nil {
			continue
		}
		if len(bindings) == 0 {
			out = append(out, PortMapping{Container: uint16(cp), Protocol: proto})
			continue
		}
		for _, b := range bindings {
			hp, err := strconv.ParseUint(b.HostPort, 10, 16)
			if err != nil {
				out = append(out, PortMapping{Container: uint16(cp), Protocol: proto})
				continue
			}
			out = append(out, PortMapping{Container: uint16(cp), Host: uint16(hp), Protocol: proto, IP: b.HostIP})
		}
	}
	slices.SortFunc(out, func(a, b PortMapping) int {
		if c := cmp.Compare(a.Container, b.Container); c != 0 {
			return c
		}
		if c := strings.Compare(a.Protocol, b.Protocol); c != 0 {
			return c
		}
		if c := strings.Compare(a.IP, b.IP); c != 0 {
			return c
		}
		return cmp.Compare(a.Host, b.Host)
	})
	return out
}

// BuildRuntimeDetails constructs RuntimeDetails from a Docker inspect response.
func BuildRuntimeDetails(inspect *docker.ContainerInspect) *RuntimeDetails {
	details := &RuntimeDetails{
		Platform: inspect.Platform,
		Created:  inspect.Created,
		Started:  inspect.State.StartedAt,
	}

	if inspect.Config.Cmd != nil {
		details.Command = strings.Join(inspect.Config.Cmd, " ")
	}

	// Environment variables. Each entry is "KEY=VALUE"; split on the first
	// "=" so values containing "=" are preserved intact.
	for _, entry := range inspect.Config.Env {
		key, value, _ := strings.Cut(entry, "=")
		details.Env = append(details.Env, EnvVar{Key: key, Value: value})
	}

	// Health status.
	if inspect.State.Health != nil {
		details.Health = inspect.State.Health.Status
	}

	// Namespace sharing.
	if inspect.HostConfig != nil {
		if ref, ok := strings.CutPrefix(inspect.HostConfig.NetworkMode, "container:"); ok {
			details.NetworkParent = ref
		}
	}

	// Networks. An empty but present map yields an empty, non-nil slice, so
	// "no networks" stays distinct from missing data.
	if inspect.NetworkSettings != nil {
		if inspect.NetworkSettings.Networks != nil {
			details.Network = make([]NetworkInfo, 0, len(inspect.NetworkSettings.Networks))
		}
		for netName, ep := range inspect.NetworkSettings.Networks {
			details.Network = append(details.Network, NetworkInfo{
				Name:      netName,
				IPAddress: ep.IPAddress,
				Gateway:   ep.Gateway,
			})
		}
		slices.SortFunc(details.Network, func(a, b NetworkInfo) int {
			return strings.Compare(a.Name, b.Name)
		})
		details.Ports = buildPortMappings(inspect.NetworkSettings.Ports)
	}

	// Volumes / mounts.
	for _, mount := range inspect.Mounts {
		details.Volumes = append(details.Volumes, VolumeInfo{
			Type:        mount.Type,
			Source:      mount.Source,
			Destination: mount.Destination,
			ReadOnly:    !mount.RW,
		})
	}

	return details
}

// ContainerStatus maps Docker container state to a simple status string.
func ContainerStatus(state *docker.ContainerState) string {
	switch {
	case state.Paused:
		return "paused"
	case state.Restarting:
		return "restarting"
	case state.Running:
		return "running"
	case state.Dead:
		return "dead"
	default:
		// Tested inside the clause body: a case expression has no block in
		// Go's coverage profile, so the mutation tool reads it as uncovered.
		if state.Status == "created" {
			return "created"
		}
		return "stopped"
	}
}
