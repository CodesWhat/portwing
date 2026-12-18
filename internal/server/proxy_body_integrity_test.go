// SPDX-License-Identifier: MIT

package server

import (
	"bytes"
	"math/rand"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
)

// A body larger than the pooled 32 KiB buffer, with no repeating window, must
// come through the proxy byte for byte under concurrent requests sharing the
// buffer pool.
func TestHandleDockerProxyLargeBodyIntact(t *testing.T) {
	body := make([]byte, 100*1024)
	rand.New(rand.NewSource(1)).Read(body)

	s, _ := newStreamRouteServer(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(body)
	}, 5, 4)

	var wg sync.WaitGroup
	for g := range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range 5 {
				req := httptest.NewRequest(http.MethodGet, "/containers/json", nil)
				rec := httptest.NewRecorder()
				s.handleDockerProxy(rec, req)
				if rec.Code != http.StatusOK {
					t.Errorf("goroutine %d iter %d: code = %d, want 200", g, i, rec.Code)
					continue
				}
				if !bytes.Equal(rec.Body.Bytes(), body) {
					t.Errorf("goroutine %d iter %d: body mismatch (got %d bytes, want %d)", g, i, rec.Body.Len(), len(body))
				}
			}
		}()
	}
	wg.Wait()
}
