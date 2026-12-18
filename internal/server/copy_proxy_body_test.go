// SPDX-License-Identifier: MIT

package server

import (
	"bytes"
	"errors"
	"io"
	"strings"
	"testing"
)

type failingWriter struct{ writes int }

func (w *failingWriter) Write([]byte) (int, error) {
	w.writes++
	return 0, errors.New("client went away")
}

// A failed client write is a dropped connection, not a daemon failure, so the
// body copy stops quietly and reports success rather than aborting the handler.
func TestCopyProxyBodyClientWriteFailureIsNotADaemonFailure(t *testing.T) {
	t.Parallel()

	w := &failingWriter{}
	if !copyProxyBody(w, strings.NewReader("rest"), []byte("first"), make([]byte, 32)) {
		t.Fatal("a failed write of the first chunk must not report a daemon failure")
	}
	if w.writes != 1 {
		t.Fatalf("writes after a failed first chunk = %d, want 1", w.writes)
	}

	w = &failingWriter{}
	if !copyProxyBody(w, strings.NewReader("rest"), nil, make([]byte, 32)) {
		t.Fatal("a failed write mid-body must not report a daemon failure")
	}
	if w.writes != 1 {
		t.Fatalf("writes after a failed body write = %d, want 1", w.writes)
	}
}

// lenRecordingReader serves data and records len(p) of every Read.
type lenRecordingReader struct {
	data []byte
	lens []int
}

func (r *lenRecordingReader) Read(p []byte) (int, error) {
	r.lens = append(r.lens, len(p))
	if len(r.data) == 0 {
		return 0, io.EOF
	}
	n := copy(p, r.data)
	r.data = r.data[n:]
	return n, nil
}

func TestCopyProxyBodyUsesSuppliedBuffer(t *testing.T) {
	t.Parallel()

	r := &lenRecordingReader{data: []byte("0123456789")}
	var out bytes.Buffer
	if !copyProxyBody(&out, r, []byte("first-"), make([]byte, 4)) {
		t.Fatal("copyProxyBody = false, want true")
	}
	if got := out.String(); got != "first-0123456789" {
		t.Fatalf("output = %q, want %q", got, "first-0123456789")
	}
	if len(r.lens) == 0 {
		t.Fatal("reader was never read")
	}
	for i, n := range r.lens {
		if n != 4 {
			t.Fatalf("read %d got len(p) = %d, want 4", i, n)
		}
	}
}

func TestReadFirstChunkUsesSuppliedBuffer(t *testing.T) {
	t.Parallel()

	r := &lenRecordingReader{data: []byte("0123456789")}
	first, err := readFirstChunk(r, make([]byte, 4))
	if err != nil {
		t.Fatal(err)
	}
	if string(first) != "0123" {
		t.Fatalf("first = %q, want %q", first, "0123")
	}
	for i, n := range r.lens {
		if n != 4 {
			t.Fatalf("read %d got len(p) = %d, want 4", i, n)
		}
	}
}

// first aliases buf on purpose, as in handleDockerProxy: the copy loop must
// write first before it reads into buf again.
func TestCopyProxyBodyAliasedFirstChunk(t *testing.T) {
	t.Parallel()

	data := []byte("ABCDEFGHIJKLMN")
	r := &lenRecordingReader{data: append([]byte(nil), data...)}
	buf := make([]byte, 4)
	first, err := readFirstChunk(r, buf)
	if err != nil {
		t.Fatalf("readFirstChunk: %v", err)
	}
	var out bytes.Buffer
	if !copyProxyBody(&out, r, first, buf) {
		t.Fatal("copyProxyBody = false, want true")
	}
	if !bytes.Equal(out.Bytes(), data) {
		t.Fatalf("output = %q, want %q", out.Bytes(), data)
	}
}
