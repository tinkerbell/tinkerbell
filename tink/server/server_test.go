package server

import (
	"context"
	"net"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/tinkerbell/tinkerbell/pkg/listener"
)

// readyChan closes when Ready is called. A second call panics, which catches
// a server that reports more than once.
type readyChan chan struct{}

func (r readyChan) Ready() { close(r) }

// Start must report ready only once the listener accepts connections, since
// the readiness probe sends traffic to the pod from then on.
func TestStartReportsReadyOnceListening(t *testing.T) {
	probe, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addrPort := probe.Addr().(*net.TCPAddr).AddrPort()
	probe.Close()

	ready := make(readyChan)
	c := NewConfig()
	c.V4 = listener.Bind{Addr: addrPort.Addr(), Port: addrPort.Port(), Enabled: true}
	c.Readiness = ready

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- c.Start(ctx, logr.Discard()) }()

	select {
	case <-ready:
	case err := <-done:
		cancel()
		t.Fatalf("Start() = %v before reporting ready", err)
	case <-time.After(10 * time.Second):
		cancel()
		t.Fatal("Start did not report ready")
	}

	conn, err := net.Dial("tcp4", addrPort.String())
	if err != nil {
		t.Errorf("dial after Ready: %v", err)
	} else {
		conn.Close()
	}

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

// A server that cannot bind must never report ready.
func TestStartDoesNotReportReadyWhenBindFails(t *testing.T) {
	held, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer held.Close()
	addrPort := held.Addr().(*net.TCPAddr).AddrPort()

	ready := make(readyChan)
	c := NewConfig()
	c.V4 = listener.Bind{Addr: addrPort.Addr(), Port: addrPort.Port(), Enabled: true}
	c.Readiness = ready

	if err := c.Start(context.Background(), logr.Discard()); err == nil {
		t.Fatal("Start() = nil on a port in use, want an error")
	}
	select {
	case <-ready:
		t.Error("Start reported ready although it could not bind")
	default:
	}
}
