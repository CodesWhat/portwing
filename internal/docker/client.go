// SPDX-License-Identifier: MIT

package docker

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"

	applog "github.com/codeswhat/portwing/internal/log"
)

// Types for Docker API responses.

type ContainerJSON struct {
	ID              string            `json:"Id"`
	Names           []string          `json:"Names"`
	Image           string            `json:"Image"`
	ImageID         string            `json:"ImageID"`
	State           string            `json:"State"`
	Status          string            `json:"Status"`
	Labels          map[string]string `json:"Labels"`
	Created         int64             `json:"Created"`
	Ports           []PortBinding     `json:"Ports"`
	Mounts          []MountPoint      `json:"Mounts"`
	NetworkSettings *NetworkSettings  `json:"NetworkSettings,omitempty"`
}

type ContainerInspect struct {
	ID              string           `json:"Id"`
	Name            string           `json:"Name"`
	State           ContainerState   `json:"State"`
	Config          ContainerConfig  `json:"Config"`
	Image           string           `json:"Image"`
	Created         string           `json:"Created"`
	HostConfig      *HostConfig      `json:"HostConfig,omitempty"`
	NetworkSettings *NetworkSettings `json:"NetworkSettings,omitempty"`
	Mounts          []MountPoint     `json:"Mounts"`
	Platform        string           `json:"Platform,omitempty"`
}

type ContainerState struct {
	Status     string       `json:"Status"`
	Running    bool         `json:"Running"`
	Paused     bool         `json:"Paused"`
	Restarting bool         `json:"Restarting"`
	OOMKilled  bool         `json:"OOMKilled"`
	Dead       bool         `json:"Dead"`
	Pid        int          `json:"Pid"`
	ExitCode   int          `json:"ExitCode"`
	StartedAt  string       `json:"StartedAt"`
	FinishedAt string       `json:"FinishedAt"`
	Health     *HealthState `json:"Health,omitempty"`
}

type HealthState struct {
	Status string `json:"Status"`
}

type ContainerConfig struct {
	Image    string            `json:"Image"`
	Labels   map[string]string `json:"Labels"`
	Cmd      []string          `json:"Cmd"`
	Env      []string          `json:"Env"`
	Hostname string            `json:"Hostname"`
}

type HostConfig struct {
	RestartPolicy RestartPolicy `json:"RestartPolicy"`
}

type RestartPolicy struct {
	Name string `json:"Name"`
}

type PortBinding struct {
	IP          string `json:"IP,omitempty"`
	PrivatePort uint16 `json:"PrivatePort"`
	PublicPort  uint16 `json:"PublicPort,omitempty"`
	Type        string `json:"Type"`
}

type MountPoint struct {
	Type        string `json:"Type"`
	Source      string `json:"Source"`
	Destination string `json:"Destination"`
	RW          bool   `json:"RW"`
}

type NetworkSettings struct {
	Networks map[string]NetworkEndpoint `json:"Networks"`
	// Ports maps "80/tcp" to its host bindings. The value is null for an
	// exposed but unpublished port.
	Ports map[string][]InspectPortBinding `json:"Ports"`
}

// InspectPortBinding is one host binding in an inspect response. It differs
// from the list-shaped PortBinding.
type InspectPortBinding struct {
	HostIP   string `json:"HostIp"`
	HostPort string `json:"HostPort"`
}

type NetworkEndpoint struct {
	IPAddress string `json:"IPAddress"`
	Gateway   string `json:"Gateway"`
}

type DockerInfo struct {
	DockerRootDir string `json:"DockerRootDir"`
}

type VersionResponse struct {
	Version    string `json:"Version"`
	APIVersion string `json:"ApiVersion"`
}

// Client communicates with the Docker daemon over a Unix domain socket
// using raw HTTP (no Docker SDK).
type Client struct {
	socketPath   string
	apiVersion   string
	httpClient   *http.Client
	streamClient *http.Client

	// dialTimeout mirrors the timeout the transports above dial with. It also
	// bounds StartExec's raw handshake when a caller's context carries no
	// deadline of its own; see StartExec for why that matters.
	dialTimeout time.Duration
}

// defaultDialTimeout is the fallback used when a Client is built without
// dialTimeout set (e.g. constructed directly by tests rather than through
// NewClient). It matches config's default REQUEST_TIMEOUT of 30s.
const defaultDialTimeout = 30 * time.Second

// idleConnTimeout closes a pooled daemon connection that has sat idle this
// long, so the per-connection goroutines from a burst of requests exit
// instead of living until the process does.
const idleConnTimeout = 90 * time.Second

// NewClient creates a Docker API client that talks to the daemon via the
// given Unix socket. requestTimeout is in seconds; it applies to normal
// requests but not to streaming endpoints.
func NewClient(socketPath string, requestTimeout int) (*Client, error) {
	if socketPath == "" {
		return nil, fmt.Errorf("docker socket path is required")
	}

	timeout := time.Duration(requestTimeout) * time.Second

	transport := &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return net.DialTimeout("unix", socketPath, timeout)
		},
		MaxIdleConns:        100,
		MaxIdleConnsPerHost: 100,
		IdleConnTimeout:     idleConnTimeout,
	}

	streamTransport := &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return net.DialTimeout("unix", socketPath, timeout)
		},
		MaxIdleConns:        100,
		MaxIdleConnsPerHost: 100,
		IdleConnTimeout:     idleConnTimeout,
	}

	c := &Client{
		socketPath:  socketPath,
		dialTimeout: timeout,
		httpClient: &http.Client{
			Transport:     transport,
			Timeout:       timeout,
			CheckRedirect: returnRedirect,
		},
		streamClient: &http.Client{
			Transport:     streamTransport,
			CheckRedirect: returnRedirect,
			// No timeout for streaming operations.
		},
	}

	// Negotiate API version with the daemon.
	if err := c.negotiateAPIVersion(context.Background()); err != nil {
		c.apiVersion = "v1.44" // fallback
	}

	return c, nil
}

// negotiateAPIVersion queries the Docker daemon for its API version and
// stores it for subsequent requests.
func (c *Client) negotiateAPIVersion(ctx context.Context) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://localhost/version", nil)
	if err != nil {
		return err
	}

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("version request: %w", err)
	}
	defer resp.Body.Close()

	var ver VersionResponse
	if err := json.NewDecoder(resp.Body).Decode(&ver); err != nil {
		return fmt.Errorf("decoding version: %w", err)
	}

	if ver.APIVersion != "" {
		c.apiVersion = "v" + ver.APIVersion
	} else {
		c.apiVersion = "v1.44"
	}

	return nil
}

// returnRedirect hands a redirect from the daemon back to the caller instead of
// following it. The daemon's router answers an unclean path (a doubled slash, a
// dot segment) with a 301 to the cleaned path. Following that here would run
// the cleaned request after the proxy already classified the unclean one, so a
// stats stream could skip the stream limit. The caller's retry is classified on
// its own path.
func returnRedirect(*http.Request, []*http.Request) error {
	return http.ErrUseLastResponse
}

// buildURL returns a full URL with the negotiated API version prefix.
// The host is irrelevant for Unix-socket transport.
func (c *Client) buildURL(path string) string {
	return "http://localhost/" + c.apiVersion + path
}

// Do performs a normal HTTP request against the Docker daemon.
func (c *Client) Do(ctx context.Context, method, path string, body io.Reader) (*http.Response, error) {
	return c.do(ctx, method, path, nil, body, c.httpClient)
}

// DoWithHeaders performs a normal HTTP request while preserving explicitly
// approved Docker API headers supplied by an authenticated caller.
func (c *Client) DoWithHeaders(ctx context.Context, method, path string, headers http.Header, body io.Reader) (*http.Response, error) {
	return c.do(ctx, method, path, headers, body, c.httpClient)
}

func (c *Client) do(ctx context.Context, method, path string, headers http.Header, body io.Reader, client *http.Client) (*http.Response, error) {
	if err := ValidateAPIPath(path); err != nil {
		return nil, err
	}
	// ParseRequestURI keeps a '#' in the query, where http.NewRequest would
	// parse it as a fragment and drop everything after it.
	target, err := url.ParseRequestURI(c.buildURL(path))
	if err != nil {
		return nil, fmt.Errorf("creating Docker API request: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, method, "http://localhost", body)
	if err != nil {
		return nil, fmt.Errorf("creating Docker API request: %w", err)
	}
	req.URL = target
	if headers != nil {
		req.Header = headers.Clone()
	}
	if body != nil && req.Header.Get("Content-Type") == "" {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("sending Docker API request %s %s: %w", method, path, err)
	}
	return resp, nil
}

// DoStream performs an HTTP request using the streaming client (no timeout).
func (c *Client) DoStream(ctx context.Context, method, path string, body io.Reader) (*http.Response, error) {
	return c.do(ctx, method, path, nil, body, c.streamClient)
}

// DoStreamWithHeaders performs a streaming request while preserving explicitly
// approved Docker API headers supplied by an authenticated caller.
func (c *Client) DoStreamWithHeaders(ctx context.Context, method, path string, headers http.Header, body io.Reader) (*http.Response, error) {
	return c.do(ctx, method, path, headers, body, c.streamClient)
}

// DoRaw forwards an arbitrary *http.Request to the Docker daemon using the
// normal (timeout-bound) client. The caller must rewrite the URL before
// calling this if the request was received from an external source.
func (c *Client) DoRaw(req *http.Request) (*http.Response, error) {
	// #nosec G704 -- caller rewrites requests to the fixed local Docker endpoint before forwarding.
	return c.httpClient.Do(req)
}

// DoStreamRaw forwards an arbitrary *http.Request using the streaming client.
func (c *Client) DoStreamRaw(req *http.Request) (*http.Response, error) {
	// #nosec G704 -- caller rewrites requests to the fixed local Docker endpoint before forwarding.
	return c.streamClient.Do(req)
}

// GetVersion returns the Docker daemon version string.
func (c *Client) GetVersion(ctx context.Context) (string, error) {
	resp, err := c.Do(ctx, http.MethodGet, "/version", nil)
	if err != nil {
		return "", fmt.Errorf("docker version request: %w", err)
	}
	defer resp.Body.Close()

	var ver VersionResponse
	if err := json.NewDecoder(resp.Body).Decode(&ver); err != nil {
		return "", fmt.Errorf("decoding docker version: %w", err)
	}
	return ver.Version, nil
}

// Ping checks connectivity to the Docker daemon.
func (c *Client) Ping(ctx context.Context) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://localhost/_ping", nil)
	if err != nil {
		return err
	}
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("docker ping: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("docker ping: unexpected status %d", resp.StatusCode)
	}
	return nil
}

// containerRefPattern matches valid Docker container IDs and names.
// Docker names allow [a-zA-Z0-9_.-] and must start with an alphanumeric.
var containerRefPattern = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.\-]{0,127}$`)

// ErrInvalidContainerRef is wrapped by every error validateContainerRef
// returns, so StatusCodeForError can map a malformed id to 400 instead of 500.
var ErrInvalidContainerRef = errors.New("invalid container id/name")

// validateContainerRef returns an error if ref is not a valid Docker container
// name or ID (safe to interpolate into a URL path segment).
func validateContainerRef(ref string) error {
	if !containerRefPattern.MatchString(ref) {
		return fmt.Errorf("%w: %q", ErrInvalidContainerRef, ref)
	}
	return nil
}

// maxDockerErrorBodyBytes bounds how much of a non-2xx Docker response body
// is read into an error message, so a misbehaving daemon or proxy can't
// inflate error text (and anything downstream, like a wire message) without
// limit.
const maxDockerErrorBodyBytes = 4 * 1024 // 4 KiB

// dockerError builds an error for a non-2xx Docker API response for the
// given action (e.g. "create exec"), including the response body's message
// when present. Docker (and proxies such as sockguard sitting in front of
// the daemon) return non-2xx bodies as {"message":"..."} JSON, so a denial
// reason like "exec denied: no commands are allowlisted" is surfaced to the
// caller instead of being discarded. body should already be bounded (e.g.
// read via maxDockerErrorBodyBytes) by the caller.
// APIError is an error response from the Docker Engine API. It carries the HTTP
// status that produced it so callers can map it to a response status without
// parsing the message.
type APIError struct {
	Action  string
	Status  int
	Message string
}

func (e *APIError) Error() string {
	if e.Message != "" {
		return fmt.Sprintf("%s: docker error (status %d): %s", e.Action, e.Status, e.Message)
	}
	return fmt.Sprintf("%s: docker error (status %d)", e.Action, e.Status)
}

func dockerError(action string, status int, body []byte) error {
	return &APIError{Action: action, Status: status, Message: extractDockerErrorMessage(body)}
}

// extractDockerErrorMessage pulls a human-readable message out of a Docker
// error response body. Docker's error bodies are usually {"message":"..."}
// JSON. sockguard's denial bodies additionally carry a "reason" field with
// the detailed denial cause (populated only when sockguard's deny_verbosity
// is "verbose"; "message" is otherwise a generic constant). When both fields
// are present and differ, they're combined as "<message>: <reason>"; when
// only one is present, it's used alone. When the body doesn't match that
// shape, or both fields are empty, the raw trimmed body is used instead.
func extractDockerErrorMessage(body []byte) string {
	trimmed := strings.TrimSpace(string(body))
	if trimmed == "" {
		return ""
	}

	var parsed struct {
		Message string `json:"message"`
		Reason  string `json:"reason"`
	}
	if err := json.Unmarshal([]byte(trimmed), &parsed); err == nil {
		msg := strings.TrimSpace(parsed.Message)
		reason := strings.TrimSpace(parsed.Reason)
		// Plain ifs, not a switch: Go's coverage profile has no block for a
		// case expression, so the mutation tool reads those as uncovered.
		if msg != "" && reason != "" && msg != reason {
			return msg + ": " + reason
		}
		if msg != "" {
			return msg
		}
		if reason != "" {
			return reason
		}
	}
	return trimmed
}

// StatusCodeForError maps a Docker API error (e.g. from RemoveContainer or
// GetContainerLogs) to the HTTP status a caller should respond with, so a
// container that doesn't exist reports 404 instead of a generic 500, and a
// conflicting operation (e.g. removing a running container without force)
// reports 409. A malformed container id or name (ErrInvalidContainerRef)
// reports 400. Anything else, including a nil error, collapses to 500.
//
// The status is read off *APIError rather than matched in the formatted
// message, because that message embeds the Docker error body and a
// caller-supplied container name can appear inside it.
func StatusCodeForError(err error) int {
	if errors.Is(err, ErrInvalidContainerRef) {
		return http.StatusBadRequest
	}
	var apiErr *APIError
	if errors.As(err, &apiErr) {
		switch apiErr.Status {
		case http.StatusNotFound, http.StatusConflict:
			return apiErr.Status
		}
	}
	return http.StatusInternalServerError
}

// ListContainers returns all containers (or only running ones if all is false).
func (c *Client) ListContainers(ctx context.Context, all bool) ([]ContainerJSON, error) {
	path := "/containers/json"
	if all {
		path += "?all=1"
	}

	resp, err := c.Do(ctx, http.MethodGet, path, nil)
	if err != nil {
		return nil, fmt.Errorf("list containers: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, maxDockerErrorBodyBytes))
		err = dockerError("list containers", resp.StatusCode, body)
		slog.Warn("docker error", "method", "ListContainers", "status", resp.StatusCode, "error", err)
		return nil, err
	}

	var containers []ContainerJSON
	if err := json.NewDecoder(resp.Body).Decode(&containers); err != nil {
		return nil, fmt.Errorf("decoding containers: %w", err)
	}
	return containers, nil
}

// InspectContainer returns detailed information about a single container.
func (c *Client) InspectContainer(ctx context.Context, id string) (*ContainerInspect, error) {
	if err := validateContainerRef(id); err != nil {
		return nil, fmt.Errorf("inspect container: %w", err)
	}
	resp, err := c.Do(ctx, http.MethodGet, "/containers/"+id+"/json", nil)
	if err != nil {
		return nil, fmt.Errorf("inspect container: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, maxDockerErrorBodyBytes))
		err = dockerError("inspect container", resp.StatusCode, body)
		slog.Warn("docker error", "method", "InspectContainer", "path", applog.Sanitize("/containers/"+id+"/json"), "status", resp.StatusCode, "error", applog.Sanitize(err.Error()))
		return nil, err
	}

	var info ContainerInspect
	if err := json.NewDecoder(resp.Body).Decode(&info); err != nil {
		return nil, fmt.Errorf("decoding container inspect: %w", err)
	}
	return &info, nil
}

// RemoveContainer deletes a container. If force is true, the container is
// killed before removal.
func (c *Client) RemoveContainer(ctx context.Context, id string, force bool) error {
	if err := validateContainerRef(id); err != nil {
		return fmt.Errorf("remove container: %w", err)
	}
	path := "/containers/" + id
	if force {
		path += "?force=1"
	}

	resp, err := c.Do(ctx, http.MethodDelete, path, nil)
	if err != nil {
		return fmt.Errorf("remove container: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusNoContent && resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, maxDockerErrorBodyBytes))
		err = dockerError("remove container", resp.StatusCode, body)
		slog.Warn("docker error", "method", "RemoveContainer", "path", applog.Sanitize(path), "status", resp.StatusCode, "error", applog.Sanitize(err.Error()))
		return err
	}
	return nil
}

// GetContainerLogs returns a stream of container logs. The caller is
// responsible for closing the returned ReadCloser.
func (c *Client) GetContainerLogs(ctx context.Context, id, tail, since, until string, follow, timestamps bool) (io.ReadCloser, error) {
	if err := validateContainerRef(id); err != nil {
		return nil, fmt.Errorf("container logs: %w", err)
	}

	q := url.Values{}
	q.Set("stdout", "1")
	q.Set("stderr", "1")
	if tail != "" {
		q.Set("tail", tail)
	}
	if since != "" {
		q.Set("since", since)
	}
	if until != "" {
		q.Set("until", until)
	}
	if follow {
		q.Set("follow", "1")
	}
	if timestamps {
		q.Set("timestamps", "1")
	}

	path := "/containers/" + id + "/logs?" + q.Encode()

	// Always the streaming client: the timeout-bound client's total deadline
	// covers the body read, so a long non-follow read would be cut off at
	// REQUEST_TIMEOUT and look like a complete, shorter log. A non-follow read
	// is bounded by idleness instead: a daemon that stops sending for
	// REQUEST_TIMEOUT has its request canceled, and the read fails as a
	// mid-body error. Follow reads are legitimately idle and stay unbounded
	// here; callers bound them through ctx.
	var idle *idleTimeoutBody
	reqCtx := ctx
	if !follow {
		timeout := c.dialTimeout
		if timeout <= 0 {
			timeout = defaultDialTimeout
		}
		var cancel context.CancelFunc
		reqCtx, cancel = context.WithCancel(ctx)
		idle = newIdleTimeoutBody(timeout, cancel)
	}
	resp, err := c.DoStream(reqCtx, http.MethodGet, path, nil)
	if err != nil {
		if idle != nil {
			idle.stop()
			if idle.timedOut() {
				err = fmt.Errorf("no response from docker for %s: %w", idle.timeout, err)
			}
		}
		return nil, fmt.Errorf("container logs: %w", err)
	}

	if resp.StatusCode != http.StatusOK {
		data, _ := io.ReadAll(io.LimitReader(resp.Body, maxDockerErrorBodyBytes))
		if closeErr := resp.Body.Close(); closeErr != nil {
			slog.Debug("closing docker response body", "method", "GetContainerLogs", "error", closeErr)
		}
		if idle != nil {
			idle.stop()
		}
		err = dockerError("container logs", resp.StatusCode, data)
		slog.Warn("docker error", "method", "GetContainerLogs", "path", applog.Sanitize("/containers/"+id+"/logs"), "status", resp.StatusCode, "error", applog.Sanitize(err.Error()))
		return nil, err
	}

	body := io.ReadCloser(resp.Body)
	if idle != nil {
		idle.body = resp.Body
		body = idle
	}
	return formattedLogReadCloser{
		ReadCloser: body,
		format:     responseLogFormat(resp.Header.Get("Content-Type"), c.apiVersion),
	}, nil
}

// CreateExec creates an exec instance in the given container and returns
// the exec ID.
func (c *Client) CreateExec(ctx context.Context, containerID string, cmd []string, user string, tty bool) (string, error) {
	if err := validateContainerRef(containerID); err != nil {
		return "", fmt.Errorf("create exec: %w", err)
	}

	type execConfig struct {
		AttachStdin  bool     `json:"AttachStdin"`
		AttachStdout bool     `json:"AttachStdout"`
		AttachStderr bool     `json:"AttachStderr"`
		Tty          bool     `json:"Tty"`
		Cmd          []string `json:"Cmd"`
		User         string   `json:"User,omitempty"`
	}

	cfg := execConfig{
		AttachStdin:  true,
		AttachStdout: true,
		AttachStderr: true,
		Tty:          tty,
		Cmd:          cmd,
		User:         user,
	}

	// execConfig holds only bools, strings and a string slice, which Marshal
	// cannot fail on.
	payload, _ := json.Marshal(cfg)

	resp, err := c.Do(ctx, http.MethodPost, "/containers/"+containerID+"/exec", bytes.NewReader(payload))
	if err != nil {
		return "", fmt.Errorf("create exec: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusCreated {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, maxDockerErrorBodyBytes))
		err = dockerError("create exec", resp.StatusCode, body)
		slog.Warn("docker error", "method", "CreateExec", "path", applog.Sanitize("/containers/"+containerID+"/exec"), "status", resp.StatusCode, "error", applog.Sanitize(err.Error()))
		return "", err
	}

	var result struct {
		ID string `json:"Id"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return "", fmt.Errorf("decoding exec id: %w", err)
	}
	return result.ID, nil
}

// StartExec starts a previously created exec instance and returns the raw
// hijacked connection for bidirectional I/O. The Docker API responds with
// 101 Switching Protocols.
func (c *Client) StartExec(ctx context.Context, execID string, tty bool) (net.Conn, error) {
	// Dial through ctx, and fall back to the same timeout the client's other
	// transports dial with (dialTimeout, set from NewClient's requestTimeout)
	// when the caller's context carries no deadline of its own.
	fallback := c.dialTimeout
	if fallback <= 0 {
		fallback = defaultDialTimeout
	}
	deadline, hasDeadline := ctx.Deadline()
	dialer := net.Dialer{}
	if !hasDeadline {
		dialer.Timeout = fallback
		deadline = time.Now().Add(fallback)
	}
	conn, err := dialer.DialContext(ctx, "unix", c.socketPath)
	if err != nil {
		return nil, fmt.Errorf("dial docker socket: %w", err)
	}
	return c.startExecOnConn(ctx, conn, deadline, execID, tty)
}

func (c *Client) startExecOnConn(ctx context.Context, conn net.Conn, deadline time.Time, execID string, tty bool) (net.Conn, error) {
	// The caller only learns of conn when StartExec returns it, so a panic
	// from here on would leave it open until the finalizer ran. Close it and
	// panic again, so the caller's own recover still sees what happened.
	defer func() {
		if r := recover(); r != nil {
			closeConn(conn, "exec start panic")
			panic(r)
		}
	}()
	cancelWatchDone := make(chan struct{})
	stopCancelWatch := context.AfterFunc(ctx, func() {
		defer close(cancelWatchDone)
		closeConn(conn, "exec start context canceled")
	})
	cancelWatchActive := true
	defer func() {
		if cancelWatchActive && !stopCancelWatch() {
			<-cancelWatchDone
		}
	}()

	// The write and the 101 read share one deadline (see UpgradeHandshake).
	// The ExecSession stays registered until this call returns, and admission
	// counts live sessions against maxExecSessions, so enough stuck bring-ups
	// would otherwise exhaust exec capacity until restart.
	body := fmt.Sprintf(`{"Detach":false,"Tty":%v}`, tty)
	path := fmt.Sprintf("/%s/exec/%s/start", c.apiVersion, execID)
	raw := fmt.Sprintf(
		"POST %s HTTP/1.1\r\nHost: localhost\r\nContent-Type: application/json\r\nConnection: Upgrade\r\nUpgrade: tcp\r\nContent-Length: %d\r\n\r\n%s",
		path, len(body), body,
	)

	resp, br, err := UpgradeHandshake(conn, deadline, func(w io.Writer) error {
		_, werr := w.Write([]byte(raw))
		return werr
	}, nil)
	if err != nil {
		var hs *HandshakeError
		errors.As(err, &hs)
		switch hs.Stage {
		case HandshakeStageDeadline:
			closeConn(conn, "exec start deadline failure")
			return nil, fmt.Errorf("setting exec start deadline: %w", hs.Err)
		case HandshakeStageWrite:
			if ctxErr := ctx.Err(); ctxErr != nil {
				return nil, fmt.Errorf("writing exec start request: %w", ctxErr)
			}
			closeConn(conn, "exec start write failure")
			return nil, fmt.Errorf("writing exec start request: %w", hs.Err)
		default:
			if ctxErr := ctx.Err(); ctxErr != nil {
				return nil, fmt.Errorf("reading exec start response: %w", ctxErr)
			}
			closeConn(conn, "exec start response failure")
			return nil, fmt.Errorf("reading exec start response: %w", hs.Err)
		}
	}

	if resp.StatusCode != http.StatusSwitchingProtocols {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, maxDockerErrorBodyBytes))
		closeConn(conn, "exec start unexpected status")
		if msg := extractDockerErrorMessage(body); msg != "" {
			return nil, fmt.Errorf("expected 101 Switching Protocols, got %d: %s", resp.StatusCode, msg)
		}
		return nil, fmt.Errorf("expected 101 Switching Protocols, got %d", resp.StatusCode)
	}

	// The handshake succeeded; clear the deadline before handing the conn off
	// so it doesn't cut short the exec session's ongoing bidirectional I/O.
	if err := conn.SetDeadline(time.Time{}); err != nil {
		closeConn(conn, "exec start deadline clear failure")
		return nil, fmt.Errorf("clearing exec start deadline: %w", err)
	}
	if !stopCancelWatch() {
		<-cancelWatchDone
		cancelWatchActive = false
		return nil, fmt.Errorf("completing exec start: %w", context.Cause(ctx))
	}
	cancelWatchActive = false

	// If the bufio reader has consumed bytes past the HTTP response, wrap
	// the connection so those bytes are not lost.
	if br.Buffered() > 0 {
		return &bufferedConn{Conn: conn, reader: br}, nil
	}

	return conn, nil
}

// bufferedConn wraps a net.Conn and prepends any bytes that were buffered
// by a bufio.Reader during the HTTP upgrade handshake.
type bufferedConn struct {
	net.Conn
	reader *bufio.Reader
}

func (bc *bufferedConn) Read(p []byte) (int, error) {
	return bc.reader.Read(p)
}

// ResizeExec changes the TTY dimensions for a running exec instance.
func (c *Client) ResizeExec(ctx context.Context, execID string, cols, rows int) error {
	path := fmt.Sprintf("/exec/%s/resize?h=%d&w=%d", execID, rows, cols)
	resp, err := c.Do(ctx, http.MethodPost, path, nil)
	if err != nil {
		return fmt.Errorf("resize exec: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusCreated {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, maxDockerErrorBodyBytes))
		return dockerError("resize exec", resp.StatusCode, body)
	}
	return nil
}

// GetEvents opens a streaming connection to the Docker events endpoint,
// filtered to container events. The caller must close the returned ReadCloser.
func (c *Client) GetEvents(ctx context.Context) (io.ReadCloser, error) {
	return c.GetEventsSince(ctx, "")
}

// GetEventsSince is GetEvents with Docker's since parameter: the daemon replays
// events it still holds from that timestamp, then streams live ones. since is
// in Docker's "<seconds>.<nanoseconds>" form (see FormatEventsSince); empty
// means live events only.
func (c *Client) GetEventsSince(ctx context.Context, since string) (io.ReadCloser, error) {
	q := url.Values{}
	q.Set("filters", `{"type":["container"]}`)
	if since != "" {
		q.Set("since", since)
	}
	path := "/events?" + q.Encode()
	resp, err := c.DoStream(ctx, http.MethodGet, path, nil)
	if err != nil {
		return nil, fmt.Errorf("docker events: %w", err)
	}

	if resp.StatusCode != http.StatusOK {
		data, _ := io.ReadAll(io.LimitReader(resp.Body, maxDockerErrorBodyBytes))
		if closeErr := resp.Body.Close(); closeErr != nil {
			slog.Debug("closing docker response body", "method", "GetEvents", "error", closeErr)
		}
		return nil, dockerError("docker events", resp.StatusCode, data)
	}

	return resp.Body, nil
}

func closeConn(conn net.Conn, context string) {
	if err := conn.Close(); err != nil {
		slog.Debug("closing docker connection", "context", context, "error", err)
	}
}

// GetDockerInfo returns system-wide Docker information (e.g. data root).
func (c *Client) GetDockerInfo(ctx context.Context) (*DockerInfo, error) {
	resp, err := c.Do(ctx, http.MethodGet, "/info", nil)
	if err != nil {
		return nil, fmt.Errorf("docker info: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, maxDockerErrorBodyBytes))
		err = dockerError("docker info", resp.StatusCode, body)
		slog.Warn("docker error", "method", "GetDockerInfo", "path", "/info", "status", resp.StatusCode, "error", err)
		return nil, err
	}

	var info DockerInfo
	if err := json.NewDecoder(resp.Body).Decode(&info); err != nil {
		return nil, fmt.Errorf("decoding docker info: %w", err)
	}
	return &info, nil
}

// GetAPIVersion returns the negotiated Docker API version string (e.g. "v1.45").
func (c *Client) GetAPIVersion() string {
	return c.apiVersion
}

// GetSocketPath returns the Unix socket path used by this client.
func (c *Client) GetSocketPath() string {
	return c.socketPath
}

// ContainerStatsResponse holds the subset of Docker stats we expose via Prometheus.
type ContainerStatsResponse struct {
	CPUStats struct {
		CPUUsage struct {
			TotalUsage uint64 `json:"total_usage"`
		} `json:"cpu_usage"`
	} `json:"cpu_stats"`
	MemoryStats struct {
		Usage uint64 `json:"usage"`
		Limit uint64 `json:"limit"`
	} `json:"memory_stats"`
	Networks map[string]struct {
		RxBytes uint64 `json:"rx_bytes"`
		TxBytes uint64 `json:"tx_bytes"`
	} `json:"networks"`
}

// ContainerStats fetches a single-shot stats snapshot for the given container ID.
func (c *Client) ContainerStats(ctx context.Context, id string) (*ContainerStatsResponse, error) {
	if err := validateContainerRef(id); err != nil {
		return nil, fmt.Errorf("container stats: %w", err)
	}
	resp, err := c.Do(ctx, http.MethodGet, "/containers/"+id+"/stats?stream=false&one-shot=true", nil)
	if err != nil {
		return nil, fmt.Errorf("container stats: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, maxDockerErrorBodyBytes))
		err = dockerError("container stats", resp.StatusCode, body)
		slog.Warn("docker error", "method", "ContainerStats", "path", applog.Sanitize("/containers/"+id+"/stats"), "status", resp.StatusCode, "error", applog.Sanitize(err.Error()))
		return nil, err
	}

	var stats ContainerStatsResponse
	if err := json.NewDecoder(resp.Body).Decode(&stats); err != nil {
		return nil, fmt.Errorf("decoding container stats: %w", err)
	}
	return &stats, nil
}
