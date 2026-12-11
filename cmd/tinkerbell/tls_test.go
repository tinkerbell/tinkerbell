package main

import (
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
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
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-logr/logr/funcr"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
)

// keyPair is a self-signed certificate for 127.0.0.1 in PEM form.
type keyPair struct {
	cert    *x509.Certificate
	certPEM []byte
	keyPEM  []byte
}

func newKeyPair(t *testing.T, serial int64) keyPair {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate key: %v", err)
	}
	return newKeyPairWithKey(t, serial, key)
}

func newRSAKeyPair(t *testing.T, serial int64) keyPair {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("generate key: %v", err)
	}
	return newKeyPairWithKey(t, serial, key)
}

func newKeyPairWithKey(t *testing.T, serial int64, key crypto.Signer) keyPair {
	t.Helper()
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(serial),
		Subject:      pkix.Name{CommonName: "tink-server"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		IPAddresses:  []net.IP{net.IPv4(127, 0, 0, 1)},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, key.Public(), key)
	if err != nil {
		t.Fatalf("create certificate: %v", err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatalf("parse certificate: %v", err)
	}
	keyDER, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatalf("marshal key: %v", err)
	}
	return keyPair{
		cert:    cert,
		certPEM: pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}),
		keyPEM:  pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER}),
	}
}

func writeFile(t *testing.T, name string, data []byte) {
	t.Helper()
	if err := os.WriteFile(name, data, 0o600); err != nil {
		t.Fatalf("write %s: %v", name, err)
	}
}

// keyPairFiles writes p to a new directory and returns the certificate and
// key file paths.
func keyPairFiles(t *testing.T, p keyPair) (certFile, keyFile string) {
	t.Helper()
	dir := t.TempDir()
	certFile, keyFile = filepath.Join(dir, "tls.crt"), filepath.Join(dir, "tls.key")
	writeFile(t, certFile, p.certPEM)
	writeFile(t, keyFile, p.keyPEM)
	return certFile, keyFile
}

// serveGRPC serves an empty gRPC server on a loopback port, with the same
// credentials cmd builds from r, and returns its address.
func serveGRPC(t *testing.T, r *certReloader) string {
	t.Helper()
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	gs := grpc.NewServer(grpc.Creds(credentials.NewTLS(&tls.Config{GetCertificate: r.GetCertificate})))
	go func() { _ = gs.Serve(lis) }()
	t.Cleanup(gs.Stop)
	return lis.Addr().String()
}

// serveHTTPS serves an HTTPS server on a loopback port, with the same TLS
// config pkg/http/server builds from r, and returns its address.
func serveHTTPS(t *testing.T, r *certReloader) string {
	t.Helper()
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	// Not httptest: it adds its own certificate, which Go serves instead of
	// GetCertificate when the client sends no server name.
	hs := &http.Server{
		Handler:           http.NotFoundHandler(),
		TLSConfig:         &tls.Config{GetCertificate: r.GetCertificate, MinVersion: tls.VersionTLS12},
		ReadHeaderTimeout: 5 * time.Second,
	}
	go func() { _ = hs.ServeTLS(lis, "", "") }()
	t.Cleanup(func() { _ = hs.Close() })
	return lis.Addr().String()
}

// servedSerial makes a new TLS handshake with addr, verifying the server
// against roots, and returns the serial number of the certificate it served.
func servedSerial(t *testing.T, addr string, roots ...*x509.Certificate) int64 {
	t.Helper()
	pool := x509.NewCertPool()
	for _, c := range roots {
		pool.AddCert(c)
	}
	conn, err := tls.DialWithDialer(&net.Dialer{Timeout: 5 * time.Second}, "tcp", addr, &tls.Config{
		RootCAs:    pool,
		NextProtos: []string{"h2"},
		MinVersion: tls.VersionTLS12,
	})
	if err != nil {
		t.Fatalf("TLS handshake with %s: %v", addr, err)
	}
	defer conn.Close()
	return conn.ConnectionState().PeerCertificates[0].SerialNumber.Int64()
}

func TestCertReloaderReloadsRenewedCertificate(t *testing.T) {
	oldPair, newPair := newKeyPair(t, 1), newKeyPair(t, 2)
	certFile, keyFile := keyPairFiles(t, oldPair)
	r, err := newCertReloader(certFile, keyFile, time.Hour, nil)
	if err != nil {
		t.Fatalf("newCertReloader() error = %v", err)
	}
	addr := serveGRPC(t, r)
	if got := servedSerial(t, addr, oldPair.cert, newPair.cert); got != 1 {
		t.Fatalf("served serial before renewal = %d, want 1", got)
	}

	if changed, err := r.reload(); changed || err != nil {
		t.Fatalf("reload() of unchanged files = %v, %v, want false, nil", changed, err)
	}

	writeFile(t, certFile, newPair.certPEM)
	writeFile(t, keyFile, newPair.keyPEM)
	if changed, err := r.reload(); !changed || err != nil {
		t.Fatalf("reload() after renewal = %v, %v, want true, nil", changed, err)
	}
	if got := servedSerial(t, addr, oldPair.cert, newPair.cert); got != 2 {
		t.Fatalf("served serial after renewal = %d, want 2", got)
	}
}

func TestCertReloaderReloadsChainChange(t *testing.T) {
	leaf, intermediate := newKeyPair(t, 1), newKeyPair(t, 2)
	certFile, keyFile := keyPairFiles(t, leaf)
	r, err := newCertReloader(certFile, keyFile, time.Hour, nil)
	if err != nil {
		t.Fatalf("newCertReloader() error = %v", err)
	}

	// The same leaf and key with a different chain must still be served.
	writeFile(t, certFile, append(append([]byte{}, leaf.certPEM...), intermediate.certPEM...))
	if changed, err := r.reload(); !changed || err != nil {
		t.Fatalf("reload() after chain change = %v, %v, want true, nil", changed, err)
	}
	if got := len(r.cert.Load().Certificate); got != 2 {
		t.Fatalf("served chain length = %d, want 2", got)
	}
}

func TestCertReloaderRun(t *testing.T) {
	oldPair, newPair := newKeyPair(t, 1), newKeyPair(t, 2)
	certFile, keyFile := keyPairFiles(t, oldPair)
	r, err := newCertReloader(certFile, keyFile, 10*time.Millisecond, nil)
	if err != nil {
		t.Fatalf("newCertReloader() error = %v", err)
	}
	addr := serveGRPC(t, r)

	// failed is closed the first time Run logs a failed reload.
	failed := make(chan struct{})
	var once sync.Once
	log := funcr.New(func(_, args string) {
		if strings.Contains(args, "failed to reload TLS certificate") {
			once.Do(func() { close(failed) })
		}
	}, funcr.Options{})

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		r.Run(ctx, log)
	}()
	t.Cleanup(func() {
		cancel()
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			t.Error("Run() did not return within 10s of its context being canceled")
		}
	})

	// A bad pair must not stop Run: it logs the error, keeps serving the old
	// certificate, and picks up the next good pair.
	writeFile(t, certFile, []byte("not a certificate"))
	select {
	case <-failed:
	case <-time.After(10 * time.Second):
		t.Fatal("Run() did not report the bad pair within 10s")
	}
	if got := servedSerial(t, addr, oldPair.cert, newPair.cert); got != 1 {
		t.Fatalf("served serial after bad pair = %d, want 1", got)
	}

	writeFile(t, certFile, newPair.certPEM)
	writeFile(t, keyFile, newPair.keyPEM)

	// Wait on the condition, not on a fixed delay. The deadline only bounds a
	// broken reloader.
	deadline := time.After(10 * time.Second)
	tick := time.NewTicker(10 * time.Millisecond)
	defer tick.Stop()
	for servedSerial(t, addr, oldPair.cert, newPair.cert) != 2 {
		select {
		case <-deadline:
			t.Fatal("server did not serve the renewed certificate within 10s")
		case <-tick.C:
		}
	}
}

func TestCertReloaderKeepsCertificateOnBadReload(t *testing.T) {
	good, other := newKeyPair(t, 1), newKeyPair(t, 2)
	tests := map[string]struct {
		certPEM []byte
		keyPEM  []byte
	}{
		"invalid certificate": {certPEM: []byte("not a certificate"), keyPEM: good.keyPEM},
		"empty certificate":   {certPEM: nil, keyPEM: good.keyPEM},
		"key does not match":  {certPEM: other.certPEM, keyPEM: good.keyPEM},
		"invalid key":         {certPEM: good.certPEM, keyPEM: []byte("not a key")},
		"empty key":           {certPEM: good.certPEM, keyPEM: nil},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			certFile, keyFile := keyPairFiles(t, good)
			r, err := newCertReloader(certFile, keyFile, time.Hour, nil)
			if err != nil {
				t.Fatalf("newCertReloader() error = %v", err)
			}
			addr := serveGRPC(t, r)

			writeFile(t, certFile, tt.certPEM)
			writeFile(t, keyFile, tt.keyPEM)
			changed, err := r.reload()
			if err == nil || changed {
				t.Fatalf("reload() = %v, %v, want false and an error for the bad pair", changed, err)
			}
			if !strings.Contains(err.Error(), certFile) {
				t.Errorf("reload() error = %q, want it to name %s", err, certFile)
			}
			if got := servedSerial(t, addr, good.cert); got != 1 {
				t.Fatalf("served serial after bad reload = %d, want 1", got)
			}
		})
	}
}

func TestCertReloaderKeepsCertificateWhenFilesMissing(t *testing.T) {
	good := newKeyPair(t, 1)
	certFile, keyFile := keyPairFiles(t, good)
	r, err := newCertReloader(certFile, keyFile, time.Hour, nil)
	if err != nil {
		t.Fatalf("newCertReloader() error = %v", err)
	}
	addr := serveGRPC(t, r)

	if err := os.Remove(keyFile); err != nil {
		t.Fatalf("remove key: %v", err)
	}
	if _, err := r.reload(); err == nil {
		t.Fatal("reload() error = nil, want an error for the missing key")
	}
	if got := servedSerial(t, addr, good.cert); got != 1 {
		t.Fatalf("served serial after failed reload = %d, want 1", got)
	}
}

func TestNewCertReloaderErrors(t *testing.T) {
	good, other := newKeyPair(t, 1), newKeyPair(t, 2)
	tests := map[string]struct {
		certPEM  []byte // nil means the file does not exist.
		keyPEM   []byte
		interval time.Duration
	}{
		"missing certificate": {certPEM: nil, keyPEM: good.keyPEM, interval: time.Hour},
		"missing key":         {certPEM: good.certPEM, keyPEM: nil, interval: time.Hour},
		"empty files":         {certPEM: []byte{}, keyPEM: []byte{}, interval: time.Hour},
		"invalid certificate": {certPEM: []byte("not a certificate"), keyPEM: good.keyPEM, interval: time.Hour},
		"key does not match":  {certPEM: other.certPEM, keyPEM: good.keyPEM, interval: time.Hour},
		"zero interval":       {certPEM: good.certPEM, keyPEM: good.keyPEM, interval: 0},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			certFile, keyFile := filepath.Join(dir, "tls.crt"), filepath.Join(dir, "tls.key")
			if tt.certPEM != nil {
				writeFile(t, certFile, tt.certPEM)
			}
			if tt.keyPEM != nil {
				writeFile(t, keyFile, tt.keyPEM)
			}
			r, err := newCertReloader(certFile, keyFile, tt.interval, nil)
			if err == nil {
				t.Fatal("newCertReloader() error = nil, want an error")
			}
			if r != nil {
				t.Fatalf("newCertReloader() = %v, want nil on error", r)
			}
		})
	}
}

func TestCertReloaderSharedByGRPCAndHTTPS(t *testing.T) {
	oldPair, newPair := newKeyPair(t, 1), newKeyPair(t, 2)
	certFile, keyFile := keyPairFiles(t, oldPair)
	r, err := newCertReloader(certFile, keyFile, time.Hour, nil)
	if err != nil {
		t.Fatalf("newCertReloader() error = %v", err)
	}
	addrs := map[string]string{"gRPC": serveGRPC(t, r), "HTTPS": serveHTTPS(t, r)}
	check := func(want int64, when string) {
		t.Helper()
		for name, addr := range addrs {
			if got := servedSerial(t, addr, oldPair.cert, newPair.cert); got != want {
				t.Errorf("%s served serial %s = %d, want %d", name, when, got, want)
			}
		}
	}
	check(1, "at startup")

	writeFile(t, certFile, []byte("not a certificate"))
	if _, err := r.reload(); err == nil {
		t.Fatal("reload() error = nil, want an error for the bad pair")
	}
	check(1, "after bad reload")

	writeFile(t, certFile, newPair.certPEM)
	writeFile(t, keyFile, newPair.keyPEM)
	if changed, err := r.reload(); !changed || err != nil {
		t.Fatalf("reload() after renewal = %v, %v, want true, nil", changed, err)
	}
	check(2, "after renewal")
}

func TestCertReloaderOnLoad(t *testing.T) {
	first, second := newKeyPair(t, 1), newKeyPair(t, 2)
	certFile, keyFile := keyPairFiles(t, first)
	var loaded []int64
	onLoad := func(c tls.Certificate) {
		leaf, err := x509.ParseCertificate(c.Certificate[0])
		if err != nil {
			t.Fatalf("parse loaded certificate: %v", err)
		}
		loaded = append(loaded, leaf.SerialNumber.Int64())
	}
	r, err := newCertReloader(certFile, keyFile, time.Hour, onLoad)
	if err != nil {
		t.Fatalf("newCertReloader() error = %v", err)
	}
	// Unchanged files and a bad pair load nothing, so onLoad isn't called.
	if _, err := r.reload(); err != nil {
		t.Fatalf("reload() of unchanged files error = %v", err)
	}
	writeFile(t, certFile, []byte("not a certificate"))
	if _, err := r.reload(); err == nil {
		t.Fatal("reload() error = nil, want an error for the bad pair")
	}
	writeFile(t, certFile, second.certPEM)
	writeFile(t, keyFile, second.keyPEM)
	if _, err := r.reload(); err != nil {
		t.Fatalf("reload() after renewal error = %v", err)
	}
	if want := []int64{1, 2}; !slices.Equal(loaded, want) {
		t.Fatalf("onLoad got serials %v, want %v", loaded, want)
	}
}

func TestWarnIfNotRSA(t *testing.T) {
	tests := map[string]struct {
		pair      keyPair
		wantLines int
	}{
		"RSA key":   {pair: newRSAKeyPair(t, 1), wantLines: 0},
		"ECDSA key": {pair: newKeyPair(t, 1), wantLines: 1},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			cert, err := tls.X509KeyPair(tt.pair.certPEM, tt.pair.keyPEM)
			if err != nil {
				t.Fatalf("X509KeyPair() error = %v", err)
			}
			var lines []string
			log := funcr.New(func(_, args string) { lines = append(lines, args) }, funcr.Options{})
			warnIfNotRSA(log)(cert)
			if len(lines) != tt.wantLines {
				t.Fatalf("logged %q, want %d lines", lines, tt.wantLines)
			}
			if tt.wantLines > 0 && !strings.Contains(lines[0], "*ecdsa.PrivateKey") {
				t.Errorf("logged %q, want the key type *ecdsa.PrivateKey", lines[0])
			}
		})
	}
}
