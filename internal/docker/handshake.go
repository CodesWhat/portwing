package docker

import (
	"bufio"
	"io"
	"net"
	"net/http"
	"time"
)

// HandshakeStage names the step of an upgrade handshake that failed.
type HandshakeStage int

const (
	// HandshakeStageDeadline is arming the handshake deadline.
	HandshakeStageDeadline HandshakeStage = iota + 1
	// HandshakeStageWrite is writing the upgrade request.
	HandshakeStageWrite
	// HandshakeStageRead is reading the daemon's response.
	HandshakeStageRead
)

// HandshakeError reports which stage of UpgradeHandshake failed so callers can
// map it to their own error text and status.
type HandshakeError struct {
	Stage HandshakeStage
	Err   error
}

func (e *HandshakeError) Error() string { return e.Err.Error() }
func (e *HandshakeError) Unwrap() error { return e.Err }

// UpgradeHandshake runs the raw HTTP upgrade against an already dialed Docker
// socket: it bounds the exchange with deadline, writes the request through
// write, and reads the daemon's response. dockerd can accept a connection and
// then never answer (a wedged daemon, or its exec subsystem deadlocked), and
// without the deadline that blocks the caller in http.ReadResponse forever
// while it holds an exec slot.
//
// The deadline is left armed on return. The caller checks the status, then
// clears it with conn.SetDeadline(time.Time{}) before the conn carries session
// I/O. The returned reader holds any bytes buffered past the response head.
// Errors are *HandshakeError. The caller owns conn and closes it on failure.
func UpgradeHandshake(conn net.Conn, deadline time.Time, write func(io.Writer) error, req *http.Request) (*http.Response, *bufio.Reader, error) {
	if err := conn.SetDeadline(deadline); err != nil {
		return nil, nil, &HandshakeError{Stage: HandshakeStageDeadline, Err: err}
	}
	if err := write(conn); err != nil {
		return nil, nil, &HandshakeError{Stage: HandshakeStageWrite, Err: err}
	}
	br := bufio.NewReader(conn)
	resp, err := http.ReadResponse(br, req)
	if err != nil {
		return nil, nil, &HandshakeError{Stage: HandshakeStageRead, Err: err}
	}
	return resp, br, nil
}
