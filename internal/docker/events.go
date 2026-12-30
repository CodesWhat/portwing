// SPDX-License-Identifier: MIT

package docker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strconv"
	"strings"
	"time"
)

// seenEventKeys bounds the dedupe set that keeps a since-backfill from handing
// the consumer an event it already processed. A reconnect re-reads at most the
// events at the since boundary, so a few thousand keys is far more than needed.
const seenEventKeys = 2048

var allowedActions = map[string]bool{
	"create":        true,
	"start":         true,
	"stop":          true,
	"die":           true,
	"kill":          true,
	"restart":       true,
	"pause":         true,
	"unpause":       true,
	"destroy":       true,
	"rename":        true,
	"update":        true,
	"oom":           true,
	"health_status": true,
}

type DockerEvent struct {
	Status   string `json:"status"`
	ID       string `json:"id"`
	From     string `json:"from"`
	Type     string `json:"Type"`
	Action   string `json:"Action"`
	Actor    Actor  `json:"Actor"`
	Time     int64  `json:"time"`
	TimeNano int64  `json:"timeNano"`

	// HealthStatus is Podman's health value. Its Docker-compatible stream
	// sends the bare action "health_status" and puts the value here, where
	// Docker puts it in the action ("health_status: healthy").
	HealthStatus string `json:"HealthStatus,omitempty"`

	// Replayed marks an event fetched through the since= backfill after the
	// stream reconnected, rather than one that arrived live. It is set by
	// EventStream, never decoded from Docker.
	Replayed bool `json:"-"`
}

// Nano returns the event time in Unix nanoseconds, falling back to the
// seconds-resolution time field older daemons send.
func (e DockerEvent) Nano() int64 {
	if e.TimeNano != 0 {
		return e.TimeNano
	}
	return e.Time * int64(time.Second)
}

// ContainerID returns the container the event is about.
func (e DockerEvent) ContainerID() string {
	if e.Actor.ID != "" {
		return e.Actor.ID
	}
	return e.ID
}

// Health reports whether e is a health_status event, and the health it names:
// "healthy", "unhealthy" or "starting", or "" when the event carries no value
// this agent recognizes.
func (e DockerEvent) Health() (status string, ok bool) {
	rest, ok := strings.CutPrefix(e.Action, "health_status")
	if !ok {
		return "", false
	}
	if rest == "" {
		rest = e.HealthStatus
	} else if rest, ok = strings.CutPrefix(rest, ": "); !ok {
		return "", false
	}
	switch rest {
	case "healthy", "unhealthy", "starting":
		return rest, true
	}
	return "", true
}

// DedupeKey returns "<id>:<timeNano>:<action>" with timeNano as a decimal
// string, the identity a consumer uses to drop an event it has already seen.
func (e DockerEvent) DedupeKey() string {
	action := e.Action
	if action == "" {
		action = e.Status
	}
	return e.ContainerID() + ":" + strconv.FormatInt(e.Nano(), 10) + ":" + action
}

// FormatEventsSince renders Unix nanoseconds in the "<seconds>.<nanoseconds>"
// form Docker's /events since parameter accepts.
func FormatEventsSince(nano int64) string {
	return fmt.Sprintf("%d.%09d", nano/int64(time.Second), nano%int64(time.Second))
}

type Actor struct {
	ID         string            `json:"ID"`
	Attributes map[string]string `json:"Attributes"`
}

// EventStream manages a resilient subscription to Docker container events.
type EventStream struct {
	client       *Client
	initialDelay time.Duration
	maxDelay     time.Duration
	after        func(time.Duration) <-chan time.Time

	// now is the wall clock used to bound a since-backfill; nil means time.Now.
	now func() time.Time

	// cursor is the newest event time (Unix nanoseconds) the stream has
	// processed, or the moment it started or last connected before any event.
	// A reconnect asks Docker for everything since it. Only the run goroutine
	// touches the fields below.
	cursor    int64
	attempted bool
	seen      map[string]struct{}
	seenOrder []string
}

func (es *EventStream) clock() time.Time {
	if es.now != nil {
		return es.now()
	}
	return time.Now()
}

// rememberKey records key and reports whether it was already known. The set is
// bounded, evicting oldest first.
func (es *EventStream) rememberKey(key string) bool {
	if _, dup := es.seen[key]; dup {
		return true
	}
	if es.seen == nil {
		es.seen = make(map[string]struct{}, seenEventKeys)
	}
	es.seen[key] = struct{}{}
	es.seenOrder = append(es.seenOrder, key)
	if len(es.seenOrder) > seenEventKeys {
		delete(es.seen, es.seenOrder[0])
		es.seenOrder = es.seenOrder[1:]
	}
	return false
}

// NewEventStream creates an EventStream that will reconnect with exponential
// backoff on failures.
func NewEventStream(client *Client) *EventStream {
	return &EventStream{
		client:       client,
		initialDelay: 5 * time.Second,
		maxDelay:     60 * time.Second,
	}
}

// Subscribe opens the Docker event stream and returns a channel of filtered
// container events. The stream automatically reconnects with exponential
// backoff on errors. Cancel the context to stop the subscription; the
// channel will be closed when the goroutine exits.
func (es *EventStream) Subscribe(ctx context.Context) (<-chan DockerEvent, error) {
	ch := make(chan DockerEvent, 64)

	go es.run(ctx, ch)

	return ch, nil
}

func (es *EventStream) run(ctx context.Context, ch chan<- DockerEvent) {
	defer close(ch)

	delay := es.initialDelay

	for {
		if ctx.Err() != nil {
			return
		}

		connectedAt := time.Now()
		err := es.readEvents(ctx, ch)

		if ctx.Err() != nil {
			return
		}

		if err != nil {
			slog.Warn("docker event stream disconnected", "error", err)
		}

		// If the connection was stable for >30s, reset backoff.
		if time.Since(connectedAt) > 30*time.Second {
			delay = es.initialDelay
		}

		slog.Info("reconnecting to docker event stream", "delay", delay)

		after := es.after
		if after == nil {
			after = time.After
		}
		select {
		case <-ctx.Done():
			return
		case <-after(delay):
		}

		// Exponential backoff.
		delay = min(delay*2, es.maxDelay)
	}
}

func (es *EventStream) readEvents(ctx context.Context, ch chan<- DockerEvent) error {
	// The first attempt streams live events only. Every later one asks Docker
	// for what happened since the last event this stream processed, so events
	// fired while the socket was down are fetched instead of lost.
	requestedAt := es.clock().UnixNano()
	if es.cursor == 0 {
		es.cursor = requestedAt
	}
	since := ""
	if es.attempted {
		since = FormatEventsSince(es.cursor)
	}
	es.attempted = true
	body, err := es.client.GetEventsSince(ctx, since)
	if err != nil {
		return err
	}
	defer body.Close()

	dec := json.NewDecoder(body)
	for {
		if ctx.Err() != nil {
			return ctx.Err()
		}

		var event DockerEvent
		if err := dec.Decode(&event); err != nil {
			if errors.Is(err, io.EOF) {
				return nil
			}
			return err
		}

		if n := event.Nano(); n > es.cursor {
			es.cursor = n
		}

		// The daemon is asked for container events only; this guards a proxy
		// or daemon that ignores the filter. An empty Type passes, as older
		// daemons omit it.
		if event.Type != "" && event.Type != "container" {
			continue
		}

		if !isAllowedAction(event.Action) {
			continue
		}

		// A since-backfill can re-send events at its boundary; drop any this
		// stream already delivered so neither a consumer nor the event
		// counters see it twice. Seconds-only events have no unique key.
		if event.TimeNano != 0 && es.rememberKey(event.DedupeKey()) {
			continue
		}
		if since != "" && event.Nano() < requestedAt {
			event.Replayed = true
		}

		select {
		case ch <- event:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

func isAllowedAction(action string) bool {
	return allowedActions[action] || strings.HasPrefix(action, "health_status: ")
}
