package secondstar

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"net"
	"net/netip"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	gssh "github.com/gliderlabs/ssh"
	"github.com/go-logr/logr"
	"github.com/tinkerbell/tinkerbell/pkg/listener"
)

// Start must return once its context is cancelled. gliderlabs/ssh resets the
// server's done channel when Serve registers a listener, so a Shutdown that
// arrives first leaves Accept with nothing to stop it and hangs the process.
func TestStartReturnsOnContextCancel(t *testing.T) {
	hostKey, err := generateHostKey()
	if err != nil {
		t.Fatal(err)
	}
	probe, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := probe.Addr().(*net.TCPAddr).AddrPort().Port()
	probe.Close()

	c := &Config{
		V4:      listener.Bind{Addr: netip.MustParseAddr("127.0.0.1"), Port: port, Enabled: true},
		HostKey: hostKey,
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- c.Start(ctx, logr.Discard()) }()

	// Give Serve time to register its listener, which is the race being guarded.
	time.Sleep(100 * time.Millisecond)
	cancel()

	select {
	case err := <-done:
		if err != nil {
			t.Errorf("Start() = %v, want nil", err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("Start did not return after its context was cancelled")
	}
}

func TestHostKeyFrom(t *testing.T) {
	tests := []struct {
		name    string
		wantErr bool
	}{
		{
			name:    "valid private key",
			wantErr: false,
		},
		{
			name:    "non-existent file",
			wantErr: true,
		},
		{
			name:    "invalid private key format",
			wantErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var keyBytes []byte
			var nonExistentFile bool
			switch tt.name {
			case "valid private key":
				privateKey, err := rsa.GenerateKey(rand.Reader, 2048)
				if err != nil {
					t.Fatal(err)
				}
				keyBytes = pem.EncodeToMemory(
					&pem.Block{
						Type:  "RSA PRIVATE KEY",
						Bytes: x509.MarshalPKCS1PrivateKey(privateKey),
					},
				)
			case "non-existent file":
				nonExistentFile = true
			case "invalid private key format":
				keyBytes = []byte("invalid-key-content")
			}

			tmpFile, err := os.CreateTemp("", "test-key-*")
			if err != nil {
				t.Fatal(err)
			}
			defer tmpFile.Close()

			if _, err := tmpFile.Write(keyBytes); err != nil {
				t.Fatal(err)
			}

			cleanup := func() { os.Remove(tmpFile.Name()) }
			filePath := tmpFile.Name()
			if nonExistentFile {
				filePath = "non-existent-file"
			}

			defer cleanup()

			signer, err := HostKeyFrom(filePath)

			if (err != nil) != tt.wantErr {
				t.Errorf("HostKeyFrom() error = %v, wantErr %v", err, tt.wantErr)
				return
			}

			if tt.wantErr && err == nil {
				t.Errorf("HostKeyFrom() did not return an error")
			}

			if !tt.wantErr && signer == nil {
				t.Errorf("HostKeyFrom() returned nil signer unexpectedly")
			}
		})
	}
}

// acceptNotifier closes accepting on the first Accept call. Serve registers the
// listener with the server before it accepts, so from then on a Shutdown
// reaches it.
type acceptNotifier struct {
	net.Listener
	once      sync.Once
	accepting chan struct{}
}

func (l *acceptNotifier) Accept() (net.Conn, error) {
	l.once.Do(func() { close(l.accepting) })
	return l.Listener.Accept()
}

// startServe runs serve on a loopback listener and waits until it accepts.
func startServe(ctx context.Context, t *testing.T) (*acceptNotifier, <-chan error) {
	t.Helper()
	lis, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	hostKey, err := generateHostKey()
	if err != nil {
		t.Fatal(err)
	}
	server := &gssh.Server{}
	server.AddHostKey(hostKey)

	n := &acceptNotifier{Listener: lis, accepting: make(chan struct{})}
	done := make(chan error, 1)
	go func() { done <- serve(ctx, logr.Discard(), server, n) }()

	select {
	case <-n.accepting:
	case err := <-done:
		t.Fatalf("serve() = %v before accepting", err)
	case <-time.After(10 * time.Second):
		t.Fatal("serve did not start accepting")
	}
	return n, done
}

// A listener that closes while ctx is live leaves the process without this
// listener, so serve must fail and take Start's errgroup down with it.
func TestServeFailsWhenListenerClosesBeforeShutdown(t *testing.T) {
	lis, done := startServe(t.Context(), t)
	addr := lis.Addr().String()
	_ = lis.Close()

	select {
	case err := <-done:
		if !errors.Is(err, net.ErrClosed) {
			t.Errorf("serve() = %v, want an error wrapping net.ErrClosed", err)
		}
		if err != nil && !strings.Contains(err.Error(), addr) {
			t.Errorf("serve() = %v, want the error to name %s", err, addr)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("serve did not return after its listener closed")
	}
}

func TestServeReturnsNilOnShutdown(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	_, done := startServe(ctx, t)
	cancel()

	select {
	case err := <-done:
		if err != nil {
			t.Errorf("serve() = %v, want nil", err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("serve did not return after its context was cancelled")
	}
}
