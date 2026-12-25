package server

import (
	"crypto/tls"
	"crypto/x509"
	"testing"
	"time"
)

// Handshakes against the server's own TLS config. The mTLS listener serves each
// handshake from the tlsReloader's clone, so both are covered.
func TestTLSKeyExchange(t *testing.T) {
	authority := newClientTestAuthority(t)
	client := authority.client(t, x509.ExtKeyUsageClientAuth, time.Now().Add(30*time.Minute))

	cases := []struct {
		name    string
		curves  []tls.CurveID // nil means Go's defaults
		max     uint16
		want    tls.CurveID // 0 means any
		refused bool
	}{
		{name: "hybrid only", curves: []tls.CurveID{tls.X25519MLKEM768}, want: tls.X25519MLKEM768},
		{name: "X25519 only", curves: []tls.CurveID{tls.X25519}, want: tls.X25519},
		{name: "P-256 only", curves: []tls.CurveID{tls.CurveP256}, want: tls.CurveP256},
		{name: "TLS 1.2", curves: []tls.CurveID{tls.X25519MLKEM768, tls.X25519}, max: tls.VersionTLS12, want: tls.X25519},
		{name: "Go defaults"},
		{name: "P-384 only", curves: []tls.CurveID{tls.CurveP384}, refused: true},
	}

	for _, listener := range []struct {
		name string
		ca   []byte
	}{{name: "server auth"}, {name: "mTLS reload clone", ca: authority.pem}} {
		t.Run(listener.name, func(t *testing.T) {
			f := startTLSReloadServer(t, listener.ca)
			for _, tc := range cases {
				t.Run(tc.name, func(t *testing.T) {
					cfg := &tls.Config{ // #nosec G402 -- test client
						InsecureSkipVerify: true,
						MinVersion:         tls.VersionTLS12,
						MaxVersion:         tc.max,
						CurvePreferences:   tc.curves,
					}
					if listener.ca != nil {
						cfg.Certificates = []tls.Certificate{client}
					}
					conn, err := tls.Dial("tcp", f.addr, cfg)
					if tc.refused {
						if err == nil {
							_ = conn.Close()
							t.Fatal("handshake succeeded, want refusal")
						}
						return
					}
					if err != nil {
						t.Fatal(err)
					}
					defer func() { _ = conn.Close() }()
					state := conn.ConnectionState()
					wantVersion := uint16(tls.VersionTLS13)
					if tc.max != 0 {
						wantVersion = tc.max
					}
					if state.Version != wantVersion || (tc.want != 0 && state.CurveID != tc.want) {
						t.Fatalf("version=%#x curve=%v, want version=%#x curve=%v", state.Version, state.CurveID, wantVersion, tc.want)
					}
				})
			}
		})
	}
}
