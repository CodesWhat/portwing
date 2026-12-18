// SPDX-License-Identifier: MIT

package docker

import (
	"bytes"
	"encoding/binary"
	"strings"
	"testing"
)

// benchLogFrames builds a multiplexed stream of n small frames, with every
// 10th frame on stderr like a chatty container would produce.
func benchLogFrames(n int) []byte {
	line := []byte(strings.Repeat("x", 79) + "\n")
	var buf bytes.Buffer
	for i := range n {
		hdr := make([]byte, 8)
		hdr[0] = 1
		if i%10 == 9 {
			hdr[0] = 2
		}
		binary.BigEndian.PutUint32(hdr[4:8], uint32(len(line)))
		buf.Write(hdr)
		buf.Write(line)
	}
	return buf.Bytes()
}

func BenchmarkDecodeMultiplexedSmallFrames(b *testing.B) {
	data := benchLogFrames(100_000)
	b.ReportAllocs()
	b.SetBytes(int64(len(data)))
	for b.Loop() {
		r := formattedLogReader{Reader: bytes.NewReader(data), format: logFormatMultiplexed}
		var total int
		if err := DecodeContainerLogStream(r, func(_ ContainerLogStream, p []byte) error {
			total += len(p)
			return nil
		}); err != nil {
			b.Fatal(err)
		}
		if total != 100_000*80 {
			b.Fatalf("total = %d", total)
		}
	}
}

// TestDecodeMultiplexedLogStreamReusesBuffer checks that reusing the payload
// buffer changes neither the bytes nor the stream labels, across frames of
// varying size including one larger than maxLogFrameSize, and that small
// frames no longer allocate one buffer each.
func TestDecodeMultiplexedLogStreamReusesBuffer(t *testing.T) {
	var stream bytes.Buffer
	type got struct {
		s ContainerLogStream
		b string
	}
	var want []got
	sizes := []int{1, 80, 7, 4096, maxLogFrameSize + 123, 3, 80, 80}
	for i, size := range sizes {
		st := byte(1 + i%2)
		payload := bytes.Repeat([]byte{byte('a' + i)}, size)
		hdr := make([]byte, 8)
		hdr[0] = st
		binary.BigEndian.PutUint32(hdr[4:8], uint32(size))
		stream.Write(hdr)
		stream.Write(payload)
		// The oversized frame is delivered in maxLogFrameSize pieces.
		for off := 0; off < size; off += maxLogFrameSize {
			end := min(off+maxLogFrameSize, size)
			want = append(want, got{ContainerLogStream(st), string(payload[off:end])})
		}
	}

	var have []got
	err := DecodeContainerLogStream(formattedLogReader{Reader: bytes.NewReader(stream.Bytes()), format: logFormatMultiplexed},
		func(s ContainerLogStream, p []byte) error {
			have = append(have, got{s, string(p)})
			return nil
		})
	if err != nil {
		t.Fatal(err)
	}
	if len(have) != len(want) {
		t.Fatalf("emits = %d, want %d", len(have), len(want))
	}
	for i := range want {
		if have[i] != want[i] {
			t.Fatalf("emit %d differs (stream %d len %d, want stream %d len %d)", i, have[i].s, len(have[i].b), want[i].s, len(want[i].b))
		}
	}

	small := benchLogFrames(1000)
	allocs := testing.AllocsPerRun(5, func() {
		_ = DecodeContainerLogStream(formattedLogReader{Reader: bytes.NewReader(small), format: logFormatMultiplexed},
			func(ContainerLogStream, []byte) error { return nil })
	})
	if allocs > 50 {
		t.Fatalf("allocs for 1000 small frames = %v, want far fewer than one per frame", allocs)
	}
}
