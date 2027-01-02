// SPDX-License-Identifier: MIT

package docker

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestResponseLogFormat(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, contentType, apiVersion string
		want                          logStreamFormat
	}{
		{"raw type at introduction", "application/vnd.docker.raw-stream", "v1.42", logFormatRaw},
		{"older ambiguous raw type", "application/vnd.docker.raw-stream", "v1.41", logFormatAuto},
		{"newer API major", "application/vnd.docker.raw-stream", "v2.0", logFormatRaw},
		{"older API major", "application/vnd.docker.raw-stream", "v0.99", logFormatAuto},
		{"missing version separator", "application/vnd.docker.raw-stream", "v1", logFormatAuto},
		{"invalid version major", "application/vnd.docker.raw-stream", "vbad.44", logFormatAuto},
		{"invalid version minor", "application/vnd.docker.raw-stream", "v1.bad", logFormatAuto},
		{"missing content type", "", "v1.44", logFormatAuto},
		{"unrecognized content type", "text/plain", "v1.44", logFormatAuto},
		{"unambiguous multiplexed type", "application/vnd.docker.multiplexed-stream", "v1.41", logFormatMultiplexed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := responseLogFormat(tc.contentType, tc.apiVersion); got != tc.want {
				t.Fatalf("format = %d, want %d", got, tc.want)
			}
		})
	}
}

func TestGetContainerLogsPreservesRawContentType(t *testing.T) {
	t.Parallel()
	payload := []byte{1, 0, 0, 0, 0, 0, 0, 5, 'h', 'e', 'l', 'l', 'o'}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/vnd.docker.raw-stream")
		_, _ = w.Write(payload)
	}))
	defer srv.Close()
	client := newTestClient(srv)
	body, err := client.GetContainerLogs(context.Background(), "raw-tty", LogOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer body.Close()
	got, err := DecodeContainerLogs(body)
	if err != nil || !bytes.Equal(got, payload) {
		t.Fatalf("raw Docker response changed: got %v, err %v, want %v", got, err, payload)
	}
}

func TestDecodeContainerLogsRejectsTruncatedHeader(t *testing.T) {
	input := append([]byte{1, 0, 0, 0, 0, 0, 0, 5, 'h', 'e', 'l', 'l', 'o'}, 2, 0, 0)
	_, err := DecodeContainerLogs(bytes.NewReader(input))
	if !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("truncated multiplexed header returned %v, want unexpected EOF", err)
	}
}

func TestDecodeContainerLogsReportsDaemonErrorFrames(t *testing.T) {
	t.Parallel()

	const diagnostic = "log driver failed"
	failure := dockerLogFrame(3, []byte(diagnostic))
	preceding := dockerLogFrame(1, []byte("container output\n"))
	following := dockerLogFrame(2, []byte("after daemon error\n"))
	for _, tc := range []struct {
		name   string
		format logStreamFormat
		input  []byte
		want   []byte
	}{
		{"first multiplexed", logFormatMultiplexed, failure, nil},
		{"first autodetected", logFormatAuto, failure, nil},
		{"after output multiplexed", logFormatMultiplexed, bytes.Join([][]byte{preceding, failure, following}, nil), []byte("container output\n")},
		{"after output autodetected", logFormatAuto, bytes.Join([][]byte{preceding, failure, following}, nil), []byte("container output\n")},
		{"raw lookalike", logFormatRaw, failure, failure},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, err := DecodeContainerLogs(formattedLogReader{Reader: bytes.NewReader(tc.input), format: tc.format})
			if tc.format == logFormatRaw {
				if err != nil {
					t.Fatalf("raw logs returned %v", err)
				}
			} else if want := "error from daemon in log stream: " + diagnostic; err == nil || err.Error() != want {
				t.Fatalf("error = %v, want %q", err, want)
			}
			if !bytes.Equal(got, tc.want) {
				t.Fatalf("logs = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestDecodeContainerLogsBoundsDaemonError(t *testing.T) {
	t.Parallel()

	message := bytes.Repeat([]byte{'x'}, maxDockerErrorBodyBytes+1)
	body := bytes.NewReader(dockerLogFrame(3, message))
	got, err := DecodeContainerLogs(body)
	want := "error from daemon in log stream: " + string(message[:maxDockerErrorBodyBytes])
	if len(got) != 0 || err == nil || err.Error() != want || body.Len() != 1 {
		t.Fatalf("output bytes = %d, wrong diagnostic = %t, unread bytes = %d", len(got), err == nil || err.Error() != want, body.Len())
	}

	for _, tc := range []struct {
		name string
		body []byte
	}{
		{"empty diagnostic", dockerLogFrame(3, nil)},
		{"truncated diagnostic", []byte{3, 0, 0, 0, 0, 0, 0, 5, 'x'}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := DecodeContainerLogs(bytes.NewReader(tc.body))
			if len(got) != 0 || err == nil || !strings.HasPrefix(err.Error(), "error from daemon in log stream:") {
				t.Fatalf("logs = %q, error = %v, want a daemon error", got, err)
			}
		})
	}

	_, err = DecodeContainerLogs(LimitContainerLogStream(bytes.NewReader(dockerLogFrame(3, message)), 10))
	if !errors.Is(err, ErrContainerLogLimitExceeded) {
		t.Fatalf("error = %v, want size limit error", err)
	}
}

func TestDecodeContainerLogsPreservesLargeFrames(t *testing.T) {
	payload := bytes.Repeat([]byte{'x'}, maxLogFrameSize+1)
	input := append([]byte{1, 0, 0, 0, 0, 4, 0, 1}, payload...)
	got, err := DecodeContainerLogs(bytes.NewReader(input))
	if err != nil || !bytes.Equal(got, payload) {
		t.Fatalf("large frame: got %d bytes, err %v, want %d bytes", len(got), err, len(payload))
	}
}

func TestDecodeContainerLogsAcceptsFrameAtByteLimit(t *testing.T) {
	t.Parallel()

	const want = "container output\n"
	frame := dockerLogFrame(byte(ContainerLogStdout), []byte(want))
	body := LimitContainerLogStream(bytes.NewReader(frame), int64(len(frame)))
	got, err := DecodeContainerLogs(body)
	if err != nil || string(got) != want {
		t.Fatalf("decoded logs = %q, error = %v, want %q with no error", got, err, want)
	}
}

func TestContainerLogFormatSurvivesLimits(t *testing.T) {
	t.Parallel()
	frame := []byte{1, 0, 0, 0, 0, 0, 0, 5, 'h', 'e', 'l', 'l', 'o'}
	for _, tc := range []struct {
		name, apiVersion, contentType string
		input, want                   []byte
		limit                         int64
		wantError                     error
	}{
		{"limited raw", "v1.44", "application/vnd.docker.raw-stream; charset=utf-8", frame, frame[:9], 9, ErrContainerLogLimitExceeded},
		{"explicit short multiplexed header", "v1.44", "application/vnd.docker.multiplexed-stream", frame[:3], nil, 3, io.ErrUnexpectedEOF},
		{"legacy ambiguous content type", "v1.41", "application/vnd.docker.raw-stream", frame, []byte("hello"), int64(len(frame)), nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", tc.contentType)
				_, _ = w.Write(tc.input)
			}))
			defer srv.Close()
			client := newTestClient(srv)
			client.apiVersion = tc.apiVersion
			body, err := client.GetContainerLogs(context.Background(), "test", LogOptions{})
			if err != nil {
				t.Fatal(err)
			}
			defer body.Close()
			got, err := DecodeContainerLogs(LimitContainerLogStream(body, tc.limit))
			if !errors.Is(err, tc.wantError) {
				t.Fatalf("error = %v, want %v", err, tc.wantError)
			}
			if !bytes.Equal(got, tc.want) {
				t.Fatalf("got %v, want %v", got, tc.want)
			}
		})
	}
}

func TestLargeLogFrameStopsOnConsumerError(t *testing.T) {
	payload := bytes.Repeat([]byte{'x'}, maxLogFrameSize+1)
	input := append([]byte{2, 0, 0, 0, 0, 4, 0, 1}, payload...)
	stop := errors.New("stop")
	calls := 0
	err := DecodeContainerLogStream(bytes.NewReader(input), func(ContainerLogStream, []byte) error {
		calls++
		return stop
	})
	if !errors.Is(err, stop) || calls != 1 {
		t.Fatalf("consumer calls %d, error %v", calls, err)
	}
}

func TestMultiplexedLogPayloadTruncation(t *testing.T) {
	for _, payloadSize := range []int{0, maxLogFrameSize} {
		t.Run(fmt.Sprint(payloadSize), func(t *testing.T) {
			input := make([]byte, 8+payloadSize)
			input[0] = 1
			binary.BigEndian.PutUint32(input[4:8], uint32(payloadSize+1))
			got, err := DecodeContainerLogs(bytes.NewReader(input))
			if !errors.Is(err, io.ErrUnexpectedEOF) || len(got) != payloadSize {
				t.Fatalf("got %d bytes, error %v; want %d bytes and unexpected EOF", len(got), err, payloadSize)
			}
		})
	}
}
