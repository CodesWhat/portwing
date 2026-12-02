// SPDX-License-Identifier: MIT

package pool

import (
	"encoding/binary"
	"sync/atomic"
	"testing"
)

func TestStreamBufferSizeIs32KiB(t *testing.T) {
	t.Parallel()
	if StreamBufferSize != 32768 {
		t.Fatalf("StreamBufferSize = %d, want 32768", StreamBufferSize)
	}
	if got := len(GetStreamBuffer()); got != 32768 {
		t.Fatalf("len(GetStreamBuffer()) = %d, want 32768", got)
	}
}

var nextMarker atomic.Uint64

// pooled reports whether put hands a buffer back that get later returns. A
// sync.Pool may drop a Put at random (always, sometimes, under -race), so one
// miss proves nothing: retry, and a pool that never keeps the buffer never
// hits. Each attempt stamps a fresh id into the buffer, so a buffer left in
// the pool by an earlier test cannot be mistaken for this one.
func pooled(t *testing.T, size int, put func([]byte), get func() []byte) bool {
	t.Helper()
	for range 500 {
		id := nextMarker.Add(1)
		buf := make([]byte, size)
		binary.LittleEndian.PutUint64(buf, id)
		put(buf)
		if got := get(); len(got) >= 8 && binary.LittleEndian.Uint64(got) == id {
			return true
		}
	}
	return false
}

// A buffer whose capacity is exactly BufferSize is the right size and goes
// back in the pool; only a smaller one is dropped.
func TestPutBufferKeepsExactlySizedBuffer(t *testing.T) {
	// Not parallel: it drains and refills the shared pool.
	if !pooled(t, BufferSize, PutBuffer, GetBuffer) {
		t.Fatal("a buffer with cap == BufferSize was never returned by the pool")
	}
}

func TestPutStreamBufferKeepsExactlySizedBuffer(t *testing.T) {
	if !pooled(t, StreamBufferSize, PutStreamBuffer, GetStreamBuffer) {
		t.Fatal("a buffer with cap == StreamBufferSize was never returned by the pool")
	}
}

// One byte under the size is dropped, so the pool never serves it.
func TestPutBufferDropsOneByteShort(t *testing.T) {
	if pooled(t, BufferSize-1, PutBuffer, GetBuffer) {
		t.Fatal("a buffer with cap == BufferSize-1 was pooled")
	}
	if pooled(t, StreamBufferSize-1, PutStreamBuffer, GetStreamBuffer) {
		t.Fatal("a buffer with cap == StreamBufferSize-1 was pooled")
	}
}
