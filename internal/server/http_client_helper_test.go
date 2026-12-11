package server

import (
	"net/http"
	"testing"
)

// newTestHTTPClient returns a client with a transport owned by the calling
// test. httptest.Server.Close calls http.DefaultTransport.CloseIdleConnections,
// so a client on the shared default transport has its in-flight connections
// broken whenever any parallel test closes its server.
func newTestHTTPClient(t testing.TB) *http.Client {
	t.Helper()
	tr := &http.Transport{}
	t.Cleanup(tr.CloseIdleConnections)
	return &http.Client{Transport: tr}
}
