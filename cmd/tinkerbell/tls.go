package main

import (
	"context"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/tls"
	"fmt"
	"os"
	"sync/atomic"
	"time"

	"github.com/go-logr/logr"
	"google.golang.org/grpc/credentials"
)

// tlsReloadInterval is how often a certReloader re-reads its files. The
// kubelet takes up to about a minute to update a mounted Secret, and
// cert-manager renews weeks before expiry, so reacting faster gains nothing.
const tlsReloadInterval = 30 * time.Second

// certReloader serves a TLS certificate and key read from files, and re-reads
// the files so that a certificate renewed on disk is served without a restart.
//
// It polls instead of watching for file system events. Polling needs no
// inotify instances or watches, which a busy node can run out of, and works
// the same whether the files are replaced in place or through the kubelet's
// symlink swap.
type certReloader struct {
	certFile string
	keyFile  string
	interval time.Duration

	cert atomic.Pointer[tls.Certificate]

	// onLoad, if set, is called with every certificate that loads, before it
	// is served.
	onLoad func(tls.Certificate)

	// sums holds the SHA-256 of the certificate and key files cert was parsed
	// from, so an unchanged pair is not parsed and logged again. A digest
	// avoids keeping a second copy of the private key. Only reload uses it.
	sums [2][sha256.Size]byte
}

// newCertReloader returns a certReloader that serves the pair in certFile and
// keyFile. It reads the files before returning, so a missing or invalid pair
// fails startup instead of the first handshake.
//
// If onLoad is not nil, it is called with the first certificate before
// newCertReloader returns, and with every changed certificate after that.
func newCertReloader(certFile, keyFile string, interval time.Duration, onLoad func(tls.Certificate)) (*certReloader, error) {
	if interval <= 0 {
		return nil, fmt.Errorf("TLS reload interval must be positive, got %s", interval)
	}
	r := &certReloader{certFile: certFile, keyFile: keyFile, interval: interval, onLoad: onLoad}
	if _, err := r.reload(); err != nil {
		return nil, err
	}
	return r, nil
}

// GetCertificate returns the last certificate that loaded successfully. It
// has the signature of tls.Config.GetCertificate.
func (r *certReloader) GetCertificate(*tls.ClientHelloInfo) (*tls.Certificate, error) {
	return r.cert.Load(), nil
}

// Run re-reads the files every interval until ctx is done. If the files can't
// be loaded, it logs the error and keeps serving the last good certificate,
// so a renewal written in two steps or a bad Secret never takes TLS down.
func (r *certReloader) Run(ctx context.Context, log logr.Logger) {
	t := time.NewTicker(r.interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		changed, err := r.reload()
		if err != nil {
			log.Error(err, "failed to reload TLS certificate, serving the previous one")
			continue
		}
		if changed {
			kv := []any{"certFile", r.certFile}
			// Leaf is nil when GODEBUG=x509keypairleaf=0.
			if leaf := r.cert.Load().Leaf; leaf != nil {
				kv = append(kv, "notAfter", leaf.NotAfter)
			}
			log.Info("reloaded TLS certificate", kv...)
		}
	}
}

// reload reads the files and, if their contents changed, serves the new pair.
// It reports whether the served certificate changed. It must not be called
// concurrently.
func (r *certReloader) reload() (bool, error) {
	certPEM, err := os.ReadFile(r.certFile)
	if err != nil {
		return false, err
	}
	keyPEM, err := os.ReadFile(r.keyFile)
	if err != nil {
		return false, err
	}
	sums := [2][sha256.Size]byte{sha256.Sum256(certPEM), sha256.Sum256(keyPEM)}
	// Compare only once a pair has loaded, so the first read always parses.
	if r.cert.Load() != nil && sums == r.sums {
		return false, nil
	}
	cert, err := tls.X509KeyPair(certPEM, keyPEM)
	if err != nil {
		return false, fmt.Errorf("failed to load key pair from %s and %s: %w", r.certFile, r.keyFile, err)
	}
	if r.onLoad != nil {
		r.onLoad(cert)
	}
	r.cert.Store(&cert)
	r.sums = sums
	return true, nil
}

// tinkServerCreds returns gRPC server credentials that ask r for the
// certificate on every handshake, so a reload applies to new connections.
func tinkServerCreds(r *certReloader) credentials.TransportCredentials {
	return credentials.NewTLS(&tls.Config{GetCertificate: r.GetCertificate})
}

// warnIfNotRSA returns a function that logs a warning when a certificate's key
// isn't RSA. iPXE only supports RSA keys for TLS, so with any other key HTTPS
// for iPXE binaries and scripts might not work. It is meant for
// newCertReloader's onLoad, because a renewal can change the key type.
// https://github.com/ipxe/ipxe/issues/1179
func warnIfNotRSA(log logr.Logger) func(tls.Certificate) {
	return func(cert tls.Certificate) {
		if _, ok := cert.PrivateKey.(*rsa.PrivateKey); !ok {
			log.Info("WARNING: iPXE only supports RSA certificates. HTTPS for Smee's iPXE binaries and scripts might not work", "certType", fmt.Sprintf("%T", cert.PrivateKey))
		}
	}
}
