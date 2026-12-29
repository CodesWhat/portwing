// SPDX-License-Identifier: MIT

package adapter

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
)

func TestServeContainerLogsSelectsStreams(t *testing.T) {
	t.Parallel()

	for _, tt := range []struct {
		name       string
		query      string
		wantStdout bool
		wantStderr bool
	}{
		{name: "absent keeps both", wantStdout: true, wantStderr: true},
		{name: "stdout false", query: "stdout=false", wantStderr: true},
		{name: "stdout zero", query: "stdout=0", wantStderr: true},
		{name: "stderr false", query: "stderr=false", wantStdout: true},
		{name: "stderr zero", query: "stderr=0", wantStdout: true},
		{name: "true keeps both", query: "stdout=true&stderr=1", wantStdout: true, wantStderr: true},
		{name: "unknown values keep both", query: "stdout=no&stderr=FALSE", wantStdout: true, wantStderr: true},
		{name: "empty values keep both", query: "stdout=&stderr=", wantStdout: true, wantStderr: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			client, calls, shutdown := newLogDaemonClient(t, http.StatusOK, nil)
			defer shutdown()

			rec := httptest.NewRecorder()
			ServeContainerLogs(rec, logRequest("/logs?"+tt.query), ContainerLogOptions{Client: client})

			if rec.Code != http.StatusOK {
				t.Fatalf("status = %d, want %d", rec.Code, http.StatusOK)
			}
			sent, err := url.ParseQuery(calls.query())
			if err != nil {
				t.Fatalf("parse daemon query: %v", err)
			}
			if got := sent.Get("stdout") == "1"; got != tt.wantStdout {
				t.Errorf("daemon query %q: stdout sent = %v, want %v", calls.query(), got, tt.wantStdout)
			}
			if got := sent.Get("stderr") == "1"; got != tt.wantStderr {
				t.Errorf("daemon query %q: stderr sent = %v, want %v", calls.query(), got, tt.wantStderr)
			}
		})
	}
}

func TestServeContainerLogsRejectsNoStreams(t *testing.T) {
	t.Parallel()

	for _, query := range []string{"stdout=false&stderr=false", "stdout=0&stderr=0&follow=1"} {
		t.Run(query, func(t *testing.T) {
			t.Parallel()

			client, calls, shutdown := newLogDaemonClient(t, http.StatusOK, nil)
			defer shutdown()

			admitted := false
			rec := httptest.NewRecorder()
			ServeContainerLogs(rec, logRequest("/logs?"+query), ContainerLogOptions{
				Client: client,
				Admit: func() (func(), bool) {
					admitted = true
					return func() {}, true
				},
			})

			if rec.Code != http.StatusBadRequest {
				t.Fatalf("status = %d, want %d", rec.Code, http.StatusBadRequest)
			}
			if want := "invalid stream selection: stdout and stderr cannot both be false\n"; rec.Body.String() != want {
				t.Fatalf("body = %q, want %q", rec.Body.String(), want)
			}
			if admitted {
				t.Fatal("a rejected selection took a stream slot")
			}
			if got := calls.count.Load(); got != 0 {
				t.Fatalf("daemon calls = %d, want 0", got)
			}
		})
	}
}
