// SPDX-License-Identifier: MIT

package mcp

import (
	"bytes"
	"errors"
	"io"
	"slices"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/codeswhat/portwing/internal/docker"
)

// FuzzDecodeContainerLogTail feeds arbitrary bytes to decodeContainerLogTail,
// the decoder behind container_logs, whose input is a container's own output.
// It decodes the same bytes a second time into frames and builds the expected
// result from them with a reference model, then verifies:
//   - The decoder never panics.
//   - At most maxLogLines lines come back, every line is a "stdout: " or
//     "stderr: " prefix plus at most maxLogLineBytes bytes, and all lines
//     together fit maxLogBytes.
//   - The kept lines are exactly the newest ones the model produces, in order.
//   - truncated is true exactly when the model dropped or cut a line.
//   - Decoder errors, including short frames and daemon errors, are forwarded
//     with the newest preceding lines still bounded and in order.
func FuzzDecodeContainerLogTail(f *testing.F) {
	// logTailFrame builds one multiplexed frame with an honest length.
	logTailFrame := func(stream byte, payload string) []byte {
		n := len(payload)
		hdr := []byte{stream, 0, 0, 0, byte(n >> 24), byte(n >> 16), byte(n >> 8), byte(n)}
		return append(hdr, payload...)
	}
	logTailJoin := func(parts ...[]byte) []byte { return bytes.Join(parts, nil) }

	// Valid multiplexed frames for both streams.
	f.Add(logTailJoin(logTailFrame(1, "one\ntwo\n"), logTailFrame(2, "err\n")))
	// A line split across frames of one stream, then ended by the other.
	f.Add(logTailJoin(logTailFrame(1, "par"), logTailFrame(1, "tial\n"), logTailFrame(2, "x"), logTailFrame(1, "y")))
	// Raw TTY stream, with and without a trailing newline.
	f.Add([]byte("tty line one\r\ntty line two\n"))
	f.Add([]byte("no newline at all"))
	// Empty input and a zero-length frame.
	f.Add([]byte{})
	f.Add(logTailFrame(1, ""))
	// Truncated header, and a truncated payload.
	f.Add([]byte{1, 0, 0, 0, 0, 0})
	f.Add(logTailJoin(logTailFrame(1, "ok\n"), []byte{2, 0, 0, 0, 0, 0, 0, 9, 'a', 'b'}))
	// Daemon errors stop decoding, including when their payload is cut short.
	daemonError := logTailFrame(3, "log driver failed")
	f.Add(daemonError)
	f.Add(logTailJoin(logTailFrame(1, "ok\npartial"), daemonError, logTailFrame(2, "ignored\n")))
	f.Add(logTailJoin(logTailFrame(2, "ok\n"), daemonError[:9]))
	f.Add(logTailFrame(3, ""))
	// A huge declared frame length with almost no payload.
	f.Add([]byte{1, 0, 0, 0, 0xff, 0xff, 0xff, 0xff, 'h', 'i', '\n'})
	// A single line longer than the bound, framed and raw, plus one that
	// straddles the cut with a multi-byte rune.
	long := strings.Repeat("a", maxLogLineBytes+1000)
	f.Add(logTailFrame(1, long+"\nafter\n"))
	f.Add([]byte(long))
	f.Add([]byte(strings.Repeat("a", maxLogLineBytes-1) + "éé\n"))
	// Many short lines over the max count, and many lines over the byte bound.
	f.Add([]byte(strings.Repeat("x\n", maxLogLines+100)))
	f.Add(logTailFrame(2, strings.Repeat(strings.Repeat("b", 1000)+"\n", 300)))
	// CRLF line endings.
	f.Add(logTailFrame(1, "a\r\nb\r\n\r\nc\r\n"))
	// Invalid UTF-8.
	f.Add(logTailFrame(1, "bad \xff\xfe\xc3 bytes\n\x80\n"))
	f.Add([]byte("raw \xf0\x9f bad\n"))

	f.Fuzz(func(t *testing.T, data []byte) {
		lines, truncated, err := decodeContainerLogTail(bytes.NewReader(data))

		// Reference decode: the same bytes into frames, copied out because the
		// decoder reuses its buffer.
		type logTailRefFrame struct {
			stream  docker.ContainerLogStream
			payload []byte
		}
		var frames []logTailRefFrame
		refErr := docker.DecodeContainerLogStream(bytes.NewReader(data), func(s docker.ContainerLogStream, p []byte) error {
			frames = append(frames, logTailRefFrame{s, slices.Clone(p)})
			return nil
		})

		// Reference model over the frames: every line, unbounded, then the
		// longest newest suffix that fits the count and byte bounds.
		var all []string
		var pending []byte
		var pendingStream docker.ContainerLogStream
		cut := false
		endLine := func() {
			line := string(pending)
			pending = pending[:0]
			if len(line) > maxLogLineBytes {
				at := maxLogLineBytes
				for at > 0 && !utf8.RuneStart(line[at]) {
					at--
				}
				line = line[:at]
				cut = true
			}
			prefix := "stdout: "
			if pendingStream == docker.ContainerLogStderr {
				prefix = "stderr: "
			}
			all = append(all, prefix+line)
		}
		for _, fr := range frames {
			if fr.stream != pendingStream && len(pending) > 0 {
				endLine()
			}
			pendingStream = fr.stream
			rest := fr.payload
			for {
				i := bytes.IndexByte(rest, '\n')
				if i < 0 {
					pending = append(pending, rest...)
					break
				}
				pending = append(pending, rest[:i]...)
				endLine()
				rest = rest[i+1:]
			}
		}
		if len(pending) > 0 {
			endLine()
		}
		first, size := len(all), 0
		for first > 0 && len(all)-first < maxLogLines && size+len(all[first-1]) <= maxLogBytes {
			first--
			size += len(all[first])
		}
		want := all[first:]
		wantTruncated := cut || first > 0

		// The tail forwards decoder errors and retains the preceding lines.
		if (err == nil) != (refErr == nil) {
			t.Fatalf("error mismatch: got %v, reference %v", err, refErr)
		}
		if err != nil && (err.Error() != refErr.Error() || errors.Is(err, io.ErrUnexpectedEOF) != errors.Is(refErr, io.ErrUnexpectedEOF)) {
			t.Fatalf("decoder error changed: got %v, reference %v", err, refErr)
		}

		// Bounds.
		if len(lines) > maxLogLines {
			t.Fatalf("%d lines, want at most %d", len(lines), maxLogLines)
		}
		total := 0
		for i, line := range lines {
			switch {
			case strings.HasPrefix(line, "stdout: "), strings.HasPrefix(line, "stderr: "):
			default:
				t.Fatalf("line %d has no stream prefix: %.40q", i, line)
			}
			if len(line) > maxLogLineBytes+len("stdout: ") {
				t.Fatalf("line %d is %d bytes, over %d", i, len(line), maxLogLineBytes+len("stdout: "))
			}
			total += len(line)
		}
		if total > maxLogBytes {
			t.Fatalf("lines total %d bytes, over %d", total, maxLogBytes)
		}

		// Newest lines, in order, and the truncated flag.
		if !slices.Equal(lines, want) {
			t.Fatalf("kept %d lines, model kept %d; first difference at %d", len(lines), len(want), firstLogTailDiff(lines, want))
		}
		if truncated != wantTruncated {
			t.Fatalf("truncated = %v, want %v (cut %v, dropped %v)", truncated, wantTruncated, cut, first > 0)
		}
	})
}

// firstLogTailDiff returns the index of the first line where a and b differ.
func firstLogTailDiff(a, b []string) int {
	for i := range min(len(a), len(b)) {
		if a[i] != b[i] {
			return i
		}
	}
	return min(len(a), len(b))
}
