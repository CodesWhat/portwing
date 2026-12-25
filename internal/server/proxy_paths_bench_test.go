// SPDX-License-Identifier: MIT

package server

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/codeswhat/portwing/internal/auth"
)

// inspectDoc builds a container-inspect style JSON object of roughly size
// bytes, with a Config.Env to redact.
func inspectDoc(size int) string {
	var sb strings.Builder
	sb.WriteString(`{"Id":"0123456789ab","Name":"/web","State":{"Running":true},"Config":{"Image":"nginx","Env":["A=1","SECRET=hunter2"],"Labels":{`)
	for i := 0; sb.Len() < size; i++ {
		if i > 0 {
			sb.WriteByte(',')
		}
		fmt.Fprintf(&sb, `"com.example.label.%d":"value-%d"`, i, i)
	}
	sb.WriteString(`}},"HostConfig":{"NetworkMode":"bridge"}}`)
	return sb.String()
}

// BenchmarkCopyHeaders measures header forwarding for a request and a response
// of typical width.
func BenchmarkCopyHeaders(b *testing.B) {
	req := http.Header{
		"Accept":          {"*/*"},
		"Accept-Encoding": {"gzip"},
		"User-Agent":      {"Docker-Client/27.0 (linux)"},
		"Connection":      {"keep-alive"},
		"X-Request-Id":    {"abc123"},
		"Authorization":   {"Bearer x"},
	}
	resp := http.Header{
		"Api-Version":         {"1.47"},
		"Content-Type":        {"application/json"},
		"Docker-Experimental": {"false"},
		"Ostype":              {"linux"},
		"Server":              {"Docker/27.0 (linux)"},
		"Date":                {"Tue, 09 Dec 2026 12:00:00 GMT"},
		"Content-Length":      {"1234"},
	}
	b.Run("request", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			dst := make(http.Header, len(req))
			copyHeaders(dst, req)
		}
	})
	b.Run("response", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			dst := make(http.Header, len(resp))
			copyHeaders(dst, resp)
		}
	})
}

// BenchmarkRedactEnv measures the readonly Config.Env rewrite at inspect sizes.
func BenchmarkRedactEnv(b *testing.B) {
	for _, size := range []int{4 << 10, 64 << 10, 1 << 20} {
		doc := inspectDoc(size)
		b.Run(fmt.Sprintf("%dKiB", size>>10), func(b *testing.B) {
			b.SetBytes(int64(len(doc)))
			b.ReportAllocs()
			for b.Loop() {
				out, err := redactEnv(strings.NewReader(doc))
				if err != nil || bytes.Contains(out, []byte("hunter2")) {
					b.Fatalf("redact: %v", err)
				}
			}
		})
	}
}

// BenchmarkProxyInspectRole drives one container inspect through the proxy as a
// full and as a readonly caller, so the cost of redaction shows against the
// plain copy. The list route is included for readonly to show it isn't buffered.
func BenchmarkProxyInspectRole(b *testing.B) {
	doc := inspectDoc(8 << 10)
	list := strings.Repeat(`{"Id":"0123456789ab","Names":["/web"],"State":"running"},`, 150)
	s, _ := newStreamRouteServer(b, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if strings.HasSuffix(r.URL.Path, "/json") && strings.Contains(r.URL.Path, "/containers/abc") {
			_, _ = io.WriteString(w, doc)
			return
		}
		_, _ = io.WriteString(w, list)
	}, 5, 4)
	for _, tc := range []struct {
		name, role, path string
	}{
		{"full_inspect", auth.RoleFull, "/containers/abc/json"},
		{"readonly_inspect", auth.RoleReadonly, "/containers/abc/json"},
		{"readonly_list", auth.RoleReadonly, "/containers/json"},
	} {
		b.Run(tc.name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				req := httptest.NewRequest(http.MethodGet, tc.path, nil)
				req = req.WithContext(context.WithValue(req.Context(), verifiedRoleContextKey{}, tc.role))
				rec := httptest.NewRecorder()
				s.handleDockerProxy(rec, req)
				if rec.Code != http.StatusOK {
					b.Fatalf("code=%d", rec.Code)
				}
			}
		})
	}
}

// BenchmarkProxyStreamCopy pushes a 4 MiB streaming response (logs) through the
// proxy's flush-per-read loop.
func BenchmarkProxyStreamCopy(b *testing.B) {
	silenceSlog(b)
	chunk := bytes.Repeat([]byte("log line of typical length for a container\n"), 100)
	const chunks = 1000
	s, _ := newStreamRouteServer(b, func(w http.ResponseWriter, _ *http.Request) {
		for range chunks {
			_, _ = w.Write(chunk)
		}
	}, 5, 4)
	b.SetBytes(int64(len(chunk) * chunks))
	b.ReportAllocs()
	for b.Loop() {
		req := httptest.NewRequest(http.MethodGet, "/containers/abc/logs?follow=1&stdout=1", nil)
		w := &benchDiscardWriter{h: http.Header{}}
		s.handleDockerProxy(w, req)
	}
}
