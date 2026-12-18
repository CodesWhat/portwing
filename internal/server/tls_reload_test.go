// SPDX-License-Identifier: MIT

package server

import (
	"context"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/codeswhat/portwing/internal/audit"
	"github.com/codeswhat/portwing/internal/config"
)

// writeServerPair writes a self-signed ECDSA server certificate with the given
// common name to dir/<name>.crt and .key, atomically, and returns both paths.
func writeServerPair(t *testing.T, dir, name, cn string) (certPath, keyPath string) {
	t.Helper()
	certPEM, keyPEM := newServerPairPEM(t, cn)
	certPath = filepath.Join(dir, name+".crt")
	keyPath = filepath.Join(dir, name+".key")
	replaceFile(t, certPath, certPEM)
	replaceFile(t, keyPath, keyPEM)
	return certPath, keyPath
}

func newServerPairPEM(t *testing.T, cn string) (certPEM, keyPEM []byte) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{
		SerialNumber: big.NewInt(time.Now().UnixNano()),
		Subject:      pkix.Name{CommonName: cn},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		DNSNames:     []string{"localhost"},
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	keyDER, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}),
		pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER})
}

// replaceFile writes through a rename so a concurrent reload never reads a
// half-written file.
func replaceFile(t *testing.T, path string, data []byte) {
	t.Helper()
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(tmp, path); err != nil {
		t.Fatal(err)
	}
}

type tlsReloadFixture struct {
	srv      *Server
	addr     string
	certPath string
	keyPath  string
	caPath   string
}

// startTLSReloadServer runs a real listener with the given initial CA bundle
// (nil means no mTLS) and server certificate CN "old".
func startTLSReloadServer(t *testing.T, caPEM []byte) *tlsReloadFixture {
	t.Helper()
	return startTLSReloadServerWith(t, caPEM, nil)
}

// startTLSReloadServerWith is startTLSReloadServer with a hook to adjust the
// config before the server is built.
func startTLSReloadServerWith(t *testing.T, caPEM []byte, mutate func(*config.Config)) *tlsReloadFixture {
	t.Helper()
	dir := t.TempDir()
	f := &tlsReloadFixture{}
	f.certPath, f.keyPath = writeServerPair(t, dir, "server", "old")
	cfg := &config.Config{
		Port:                 "0",
		BindAddress:          "127.0.0.1",
		AllowUnauthenticated: true,
		AuditBufferSize:      64,
		NonceLRUSize:         100,
		DDPollInterval:       30,
		TLSCert:              f.certPath,
		TLSKey:               f.keyPath,
	}
	if caPEM != nil {
		f.caPath = filepath.Join(dir, "ca.pem")
		replaceFile(t, f.caPath, caPEM)
		cfg.TLSClientCA = f.caPath
	}
	if mutate != nil {
		mutate(cfg)
	}
	dockerClient, stop := newStubDockerClient(t)
	t.Cleanup(stop)
	srv, err := NewServer(cfg, dockerClient, &stubServerAdapter{})
	if err != nil {
		t.Fatal(err)
	}
	f.srv = srv
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = srv.ListenAndServe()
	}()
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = srv.Shutdown(ctx)
		<-done
	})
	deadline := time.Now().Add(5 * time.Second)
	for srv.Addr() == nil {
		if time.Now().After(deadline) {
			t.Fatal("server never bound")
		}
		time.Sleep(5 * time.Millisecond)
	}
	f.addr = srv.Addr().String()
	return f
}

// get issues GET /health over a fresh TLS connection and returns the CN of the
// leaf the server presented.
func (f *tlsReloadFixture) get(client *tls.Certificate) (string, error) {
	cfg := &tls.Config{InsecureSkipVerify: true, MinVersion: tls.VersionTLS12} // #nosec G402 -- test client reads the presented leaf
	if client != nil {
		cfg.Certificates = []tls.Certificate{*client}
	}
	tr := &http.Transport{TLSClientConfig: cfg, DisableKeepAlives: true}
	defer tr.CloseIdleConnections()
	c := &http.Client{Transport: tr, Timeout: 3 * time.Second}
	resp, err := c.Get("https://" + f.addr + "/health")
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	return resp.TLS.PeerCertificates[0].Subject.CommonName, nil
}

func (f *tlsReloadFixture) mustServe(t *testing.T, client *tls.Certificate, wantCN string) {
	t.Helper()
	cn, err := f.get(client)
	if err != nil || cn != wantCN {
		t.Fatalf("leaf=%q err=%v, want %q", cn, err, wantCN)
	}
}

func (f *tlsReloadFixture) lastReload(t *testing.T) audit.Record {
	t.Helper()
	records := f.srv.auditor.Records(64)
	for i := len(records) - 1; i >= 0; i-- {
		if records[i].Event == audit.EventTLSReload {
			return records[i]
		}
	}
	t.Fatal("no tls_reload audit record")
	return audit.Record{}
}

func TestTLSReloadServesNewLeaf(t *testing.T) {
	f := startTLSReloadServer(t, nil)
	f.mustServe(t, nil, "old")

	certPEM, keyPEM := newServerPairPEM(t, "new")
	replaceFile(t, f.certPath, certPEM)
	replaceFile(t, f.keyPath, keyPEM)
	f.srv.reloadTLS()

	f.mustServe(t, nil, "new")
	if r := f.lastReload(t); r.Outcome != audit.OutcomeAllowed || r.Operation != "sighup" {
		t.Fatalf("audit record = %+v, want allowed sighup", r)
	}
}

func TestTLSReloadKeepsExistingConnection(t *testing.T) {
	f := startTLSReloadServer(t, nil)
	conn, err := tls.Dial("tcp", f.addr, &tls.Config{InsecureSkipVerify: true, MinVersion: tls.VersionTLS12}) // #nosec G402
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()

	certPEM, keyPEM := newServerPairPEM(t, "new")
	replaceFile(t, f.certPath, certPEM)
	replaceFile(t, f.keyPath, keyPEM)
	f.srv.reloadTLS()

	if cn := conn.ConnectionState().PeerCertificates[0].Subject.CommonName; cn != "old" {
		t.Fatalf("open connection leaf = %q, want old", cn)
	}
	f.mustServe(t, nil, "new")
}

func TestTLSReloadRefusesBadKeyPair(t *testing.T) {
	for name, corrupt := range map[string]func(t *testing.T, f *tlsReloadFixture){
		"mismatched": func(t *testing.T, f *tlsReloadFixture) {
			_, otherKey := newServerPairPEM(t, "other")
			replaceFile(t, f.keyPath, otherKey)
		},
		"corrupt key": func(t *testing.T, f *tlsReloadFixture) {
			replaceFile(t, f.keyPath, []byte("not a key"))
		},
		"corrupt cert": func(t *testing.T, f *tlsReloadFixture) {
			replaceFile(t, f.certPath, []byte("not a cert"))
		},
		"missing": func(t *testing.T, f *tlsReloadFixture) {
			if err := os.Remove(f.certPath); err != nil {
				t.Fatal(err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := startTLSReloadServer(t, nil)
			corrupt(t, f)
			f.srv.reloadTLS()
			f.mustServe(t, nil, "old")
			if r := f.lastReload(t); r.Outcome != audit.OutcomeError || r.Reason == "" {
				t.Fatalf("audit record = %+v, want error with a reason", r)
			}
		})
	}
}

func TestTLSReloadRefusesBadClientCA(t *testing.T) {
	authority := newClientTestAuthority(t)
	f := startTLSReloadServer(t, authority.pem)
	valid := authority.client(t, x509.ExtKeyUsageClientAuth, time.Now().Add(30*time.Minute))
	f.mustServe(t, &valid, "old")

	for name, content := range map[string][]byte{
		"empty":   {},
		"garbage": []byte("-----BEGIN CERTIFICATE-----\nnot base64 !!\n-----END CERTIFICATE-----\n"),
	} {
		t.Run(name, func(t *testing.T) {
			replaceFile(t, f.caPath, content)
			f.srv.reloadTLS()

			if r := f.lastReload(t); r.Outcome != audit.OutcomeError {
				t.Fatalf("audit record = %+v, want error", r)
			}
			if _, err := f.get(nil); err == nil {
				t.Fatal("client without a certificate was admitted")
			}
			f.mustServe(t, &valid, "old")
		})
	}
}

func TestTLSReloadMissingClientCAKeepsVerification(t *testing.T) {
	authority := newClientTestAuthority(t)
	f := startTLSReloadServer(t, authority.pem)
	valid := authority.client(t, x509.ExtKeyUsageClientAuth, time.Now().Add(30*time.Minute))
	if err := os.Remove(f.caPath); err != nil {
		t.Fatal(err)
	}
	f.srv.reloadTLS()
	if r := f.lastReload(t); r.Outcome != audit.OutcomeError {
		t.Fatalf("audit record = %+v, want error", r)
	}
	if _, err := f.get(nil); err == nil {
		t.Fatal("client without a certificate was admitted")
	}
	f.mustServe(t, &valid, "old")
}

func TestTLSReloadRotatedClientCA(t *testing.T) {
	oldCA := newClientTestAuthority(t)
	newCA := newClientTestAuthority(t)
	f := startTLSReloadServer(t, oldCA.pem)
	fromOld := oldCA.client(t, x509.ExtKeyUsageClientAuth, time.Now().Add(30*time.Minute))
	fromNew := newCA.client(t, x509.ExtKeyUsageClientAuth, time.Now().Add(30*time.Minute))

	f.mustServe(t, &fromOld, "old")
	if _, err := f.get(&fromNew); err == nil {
		t.Fatal("client from the new CA admitted before rotation")
	}

	replaceFile(t, f.caPath, newCA.pem)
	f.srv.reloadTLS()

	f.mustServe(t, &fromNew, "old")
	if _, err := f.get(&fromOld); err == nil {
		t.Fatal("client from the old CA admitted after rotation")
	}
	if _, err := f.get(nil); err == nil {
		t.Fatal("client without a certificate admitted")
	}
}

func TestTLSReloadKeepsClientAuthMode(t *testing.T) {
	authority := newClientTestAuthority(t)
	newCA := newClientTestAuthority(t)
	f := startTLSReloadServer(t, authority.pem)
	replaceFile(t, f.caPath, newCA.pem)
	f.srv.reloadTLS()
	if got := f.srv.httpServer.TLSConfig.ClientAuth; got != tls.RequireAndVerifyClientCert {
		t.Fatalf("ClientAuth = %v after reload", got)
	}
	cfg, err := f.srv.tlsReload.getConfigForClient(nil)
	if err != nil || cfg == nil || cfg.ClientAuth != tls.RequireAndVerifyClientCert ||
		cfg.MinVersion != tls.VersionTLS12 || len(cfg.CipherSuites) == 0 {
		t.Fatalf("per-handshake config = %+v err=%v, lost a setting", cfg, err)
	}
	wantPool := x509.NewCertPool()
	if !wantPool.AppendCertsFromPEM(newCA.pem) {
		t.Fatal("could not build the expected client CA pool")
	}
	if cfg.ClientCAs == nil || !cfg.ClientCAs.Equal(wantPool) {
		t.Fatal("per-handshake ClientCAs is not the reloaded pool")
	}
	if want := []string{"h2", "http/1.1"}; !slices.Equal(cfg.NextProtos, want) {
		t.Fatalf("NextProtos = %v, want %v", cfg.NextProtos, want)
	}
	base := f.srv.httpServer.TLSConfig
	if len(base.CurvePreferences) == 0 || !slices.Equal(cfg.CurvePreferences, base.CurvePreferences) {
		t.Fatalf("CurvePreferences = %v, want %v", cfg.CurvePreferences, base.CurvePreferences)
	}
}

func TestTLSReloadKeepsALPN(t *testing.T) {
	authority := newClientTestAuthority(t)
	f := startTLSReloadServer(t, authority.pem)
	valid := authority.client(t, x509.ExtKeyUsageClientAuth, time.Now().Add(30*time.Minute))

	negotiated := func() string {
		t.Helper()
		conn, err := tls.Dial("tcp", f.addr, &tls.Config{ // #nosec G402 -- test client
			InsecureSkipVerify: true,
			MinVersion:         tls.VersionTLS12,
			NextProtos:         []string{"h2"},
			Certificates:       []tls.Certificate{valid},
		})
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = conn.Close() }()
		return conn.ConnectionState().NegotiatedProtocol
	}

	if got := negotiated(); got != "h2" {
		t.Fatalf("NegotiatedProtocol before reload = %q, want h2", got)
	}
	f.srv.reloadTLS()
	if got := negotiated(); got != "h2" {
		t.Fatalf("NegotiatedProtocol after reload = %q, want h2", got)
	}
}

func TestTLSReloadOnSIGHUPChannel(t *testing.T) {
	f := startTLSReloadServer(t, nil)
	certPEM, keyPEM := newServerPairPEM(t, "new")
	replaceFile(t, f.certPath, certPEM)
	replaceFile(t, f.keyPath, keyPEM)
	f.srv.hupCh <- syscall.SIGHUP

	deadline := time.Now().Add(3 * time.Second)
	for {
		if cn, err := f.get(nil); err == nil && cn == "new" {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("SIGHUP never swapped the certificate")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// A failed authorized_keys reload on SIGHUP must not stop the TLS reload.
func TestTLSReloadRunsWhenAuthorizedKeysReloadFails(t *testing.T) {
	pub, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	keysPath := writeAuthorizedKeys(t, pub)
	f := startTLSReloadServerWith(t, nil, func(c *config.Config) {
		c.AuthorizedKeysFile = keysPath
		c.AllowUnauthenticated = false
	})
	f.mustServe(t, nil, "old")

	if err := os.Remove(keysPath); err != nil {
		t.Fatal(err)
	}
	certPEM, keyPEM := newServerPairPEM(t, "new")
	replaceFile(t, f.certPath, certPEM)
	replaceFile(t, f.keyPath, keyPEM)
	f.srv.hupCh <- syscall.SIGHUP

	deadline := time.Now().Add(3 * time.Second)
	for {
		if cn, err := f.get(nil); err == nil && cn == "new" {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("TLS reload did not run after the authorized_keys reload failed")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestTLSReloaderBeforeLoad(t *testing.T) {
	r := newTLSReloader("c", "k", "", &tls.Config{}, nil)
	if _, err := r.getCertificate(nil); err == nil {
		t.Fatal("getCertificate succeeded before any certificate loaded")
	}
	if cfg, err := r.getConfigForClient(nil); cfg != nil || err != nil {
		t.Fatalf("getConfigForClient = %v, %v before load", cfg, err)
	}
}

func TestReloadTLSWithoutNativeTLS(t *testing.T) {
	s := &Server{}
	s.reloadTLS() // must not panic
}

func TestTLSReloadRaceWithHandshakes(t *testing.T) {
	authority := newClientTestAuthority(t)
	f := startTLSReloadServer(t, authority.pem)
	valid := authority.client(t, x509.ExtKeyUsageClientAuth, time.Now().Add(30*time.Minute))
	certA, keyA := newServerPairPEM(t, "a")
	certB, keyB := newServerPairPEM(t, "b")

	var stop atomic.Bool
	var failures atomic.Int32
	var wg sync.WaitGroup
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for !stop.Load() {
				if cn, err := f.get(&valid); err != nil || (cn != "old" && cn != "a" && cn != "b") {
					failures.Add(1)
				}
			}
		}()
	}
	// The cert and key are two files, so a reload can catch them mid-swap and
	// refuse, which is fine: every handshake still gets a valid leaf.
	for i := range 40 {
		cert, key := certA, keyA
		if i%2 == 1 {
			cert, key = certB, keyB
		}
		replaceFile(t, f.certPath, cert)
		replaceFile(t, f.keyPath, key)
		f.srv.reloadTLS()
	}
	stop.Store(true)
	wg.Wait()
	if n := failures.Load(); n != 0 {
		t.Fatalf("%d handshakes failed during reloads", n)
	}
}
