// SPDX-License-Identifier: MIT

package edge

import (
	"bytes"
	"encoding/binary"
	"testing"
)

// referenceExecDemux decodes a whole non-TTY exec stream in one pass. It shares
// no code with execDemuxer: it walks the headers over the full buffer with
// plain offsets. A bad header or an oversized length stops the walk with an
// error; a trailing partial header yields nothing and a trailing partial
// payload yields the bytes that arrived, neither of which is an error.
func referenceExecDemux(stream []byte) (out []byte, bad bool) {
	pos := 0
	for pos < len(stream) {
		if len(stream)-pos < 8 {
			return out, false
		}
		h := stream[pos : pos+8]
		if h[0] > 3 || h[1] != 0 || h[2] != 0 || h[3] != 0 {
			return out, true
		}
		size32 := binary.BigEndian.Uint32(h[4:8])
		if size32 > 256*1024 {
			return out, true
		}
		size := int(size32)
		pos += 8
		end := min(pos+size, len(stream))
		out = append(out, stream[pos:end]...)
		pos = end
	}
	return out, false
}

// execSplitSizes turns the fuzzer's split bytes into chunk sizes of 1 to 32
// bytes, cycling through them. With no split bytes the whole stream is one
// chunk.
func execSplitSizes(splits []byte, total int) []int {
	if len(splits) == 0 {
		return []int{total}
	}
	var sizes []int
	for i, left := 0, total; left > 0; i++ {
		n := min(int(splits[i%len(splits)])%32+1, left)
		sizes = append(sizes, n)
		left -= n
	}
	return sizes
}

// FuzzExecDemuxer feeds an arbitrary byte stream to execDemuxer in arbitrary
// read-sized chunks and checks it against referenceExecDemux, which decodes
// the same stream in one pass. Output, and whether the stream was rejected,
// must not depend on where the reads split it, and decode must only ever hand
// back a prefix of the chunk it compacted in place.
func FuzzExecDemuxer(f *testing.F) {
	hdr := func(stream byte, size uint32) []byte {
		h := make([]byte, execFrameHeaderLen)
		h[0] = stream
		binary.BigEndian.PutUint32(h[4:], size)
		return h
	}
	cat := func(parts ...[]byte) []byte { return bytes.Join(parts, nil) }

	two := cat(mkExecFrame(1, "out"), mkExecFrame(2, "err"))
	badByte1 := mkExecFrame(1, "x")
	badByte1[1] = 1

	f.Add([]byte{}, []byte{})
	f.Add(mkExecFrame(1, "hello"), []byte{})
	f.Add(two, []byte{})
	for k := 0; k < execFrameHeaderLen; k++ {
		f.Add(two, []byte{byte(k), 31})
	}
	f.Add(mkExecFrame(1, ""), []byte{0})
	f.Add(cat(mkExecFrame(1, "a"), mkExecFrame(2, ""), mkExecFrame(1, "b")), []byte{2})
	f.Add(cat(hdr(1, execMaxFrameBytes), []byte("short")), []byte{3})
	f.Add(mkExecFrame(3, "daemon"), []byte{})
	f.Add(cat(mkExecFrame(1, "before"), mkExecFrame(4, "x")), []byte{4})
	f.Add(badByte1, []byte{})
	f.Add(cat(mkExecFrame(1, "before"), hdr(1, execMaxFrameBytes+1)), []byte{5})

	f.Fuzz(func(t *testing.T, data, splits []byte) {
		want, wantBad := referenceExecDemux(data)

		var d execDemuxer
		var got []byte
		gotBad := false
		off := 0
		for _, n := range execSplitSizes(splits, len(data)) {
			chunk := append([]byte(nil), data[off:off+n]...)
			off += n
			payload, err := d.decode(chunk)
			if len(payload) > len(chunk) {
				t.Fatalf("decode returned %d bytes from a %d byte chunk", len(payload), len(chunk))
			}
			if len(payload) > 0 && &payload[0] != &chunk[0] {
				t.Fatalf("decode returned a slice that is not a prefix of its input chunk")
			}
			got = append(got, payload...)
			if err != nil {
				gotBad = true
				break
			}
		}

		if gotBad != wantBad {
			t.Fatalf("error = %v, reference says %v (data %x, splits %x)", gotBad, wantBad, data, splits)
		}
		if !bytes.Equal(got, want) {
			t.Fatalf("decoded %x, reference decoded %x (data %x, splits %x)", got, want, data, splits)
		}
	})
}

// mkExecFrame lives in this file, not tunnel_test.go, because ClusterFuzzLite
// compiles each fuzz file without the package's other _test.go files.
// mkExecFrame builds one frame of Docker's stream multiplexing: the stream
// type byte, three zero bytes, a 4-byte big-endian payload length, then the
// payload.
func mkExecFrame(stream byte, payload string) []byte {
	frame := make([]byte, execFrameHeaderLen+len(payload))
	frame[0] = stream
	binary.BigEndian.PutUint32(frame[4:], uint32(len(payload)))
	copy(frame[execFrameHeaderLen:], payload)
	return frame
}
