// SPDX-License-Identifier: MIT

package auth

import (
	"strconv"
	"testing"
)

// BenchmarkNonceAdd measures recording a fresh nonce, the replay path every
// verified request takes. The cache is rebuilt off the clock before it fills.
func BenchmarkNonceAdd(b *testing.B) {
	const size = 8192
	nonces := make([]string, size)
	for i := range nonces {
		nonces[i] = "nonce-" + strconv.Itoa(i) + "-0123456789abcdef"
	}
	b.ReportAllocs()
	var lru *NonceLRU
	i := size
	for b.Loop() {
		if i == size {
			b.StopTimer()
			if lru != nil {
				lru.Close()
			}
			lru = NewNonceLRU(size, 60)
			i = 0
			b.StartTimer()
		}
		_ = lru.Add("0123456789abcdef", nonces[i])
		i++
	}
	lru.Close()
}
