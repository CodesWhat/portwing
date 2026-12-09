package server

import (
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"os"
	"sync"
	"sync/atomic"
)

// tlsMaterial is one consistent set of listener TLS inputs. Reload builds a
// fresh value and swaps the pointer, so a handshake never sees a certificate
// from one load and a client CA pool from another.
type tlsMaterial struct {
	cert *tls.Certificate
	// pool is nil when TLS_CLIENT_CA is not configured.
	pool *x509.CertPool
}

// tlsReloader serves the listener certificate and client CA pool from an
// atomically swapped holder, so SIGHUP can replace them without a restart.
// The tls.Config's ClientAuth mode is fixed at construction and never touched
// here: a reload can only change which certificates and CAs are used.
type tlsReloader struct {
	certFile string
	keyFile  string
	caFile   string
	// base is the listener's tls.Config. Per-handshake configs are clones of
	// it, so min version, cipher suites, curves, ALPN and ClientAuth carry over.
	base *tls.Config

	cur atomic.Pointer[tlsMaterial]
	// mu serializes reloads so two SIGHUPs can't interleave their reads.
	mu sync.Mutex
}

func newTLSReloader(certFile, keyFile, caFile string, base *tls.Config, pool *x509.CertPool) *tlsReloader {
	r := &tlsReloader{certFile: certFile, keyFile: keyFile, caFile: caFile, base: base}
	r.cur.Store(&tlsMaterial{pool: pool})
	return r
}

// readMaterial loads and validates the key pair and, when configured, the CA
// bundle. It never touches the live material.
func (r *tlsReloader) readMaterial() (*tlsMaterial, error) {
	pair, err := tls.LoadX509KeyPair(r.certFile, r.keyFile)
	if err != nil {
		return nil, fmt.Errorf("loading TLS_CERT and TLS_KEY: %w", err)
	}
	m := &tlsMaterial{cert: &pair}
	if r.caFile != "" {
		// #nosec G304 G703 -- TLS_CLIENT_CA is operator configuration, never request input.
		trust, err := os.ReadFile(r.caFile)
		if err != nil {
			return nil, fmt.Errorf("reading TLS_CLIENT_CA: %w", err)
		}
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM(trust) {
			return nil, errors.New("TLS_CLIENT_CA must contain a PEM certificate")
		}
		m.pool = pool
	}
	return m, nil
}

// reload validates new material and swaps it in. On any error the previous
// material stays live.
func (r *tlsReloader) reload() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	m, err := r.readMaterial()
	if err != nil {
		return err
	}
	r.cur.Store(m)
	return nil
}

// getCertificate is tls.Config.GetCertificate.
func (r *tlsReloader) getCertificate(*tls.ClientHelloInfo) (*tls.Certificate, error) {
	m := r.cur.Load()
	if m == nil || m.cert == nil {
		return nil, errors.New("TLS certificate not loaded")
	}
	return m.cert, nil
}

// getConfigForClient is tls.Config.GetConfigForClient. It hands each handshake
// the current client CA pool. Returning nil, nil keeps the listener's own
// config, which already carries ClientAuth and the startup pool.
func (r *tlsReloader) getConfigForClient(*tls.ClientHelloInfo) (*tls.Config, error) {
	m := r.cur.Load()
	if m == nil || m.cert == nil || m.pool == nil {
		return nil, nil
	}
	cfg := r.base.Clone()
	cfg.GetConfigForClient = nil
	cfg.ClientCAs = m.pool
	return cfg, nil
}
