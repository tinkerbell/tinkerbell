package server

import (
	"context"
	"errors"
	"net"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/insomniacslk/dhcp/dhcpv6"
)

type recordingHandler struct {
	handle func(context.Context)
}

func (r recordingHandler) Handle(ctx context.Context, _ net.PacketConn, _ net.Addr, _ dhcpv6.DHCPv6) {
	if r.handle != nil {
		r.handle(ctx)
	}
}

func TestEnqueueDropsWhenQueueFull(t *testing.T) {
	s := NewServer("", &net.UDPAddr{})
	s.HandlerWorkers = 1
	s.QueueSize = 1
	s.setDefaults()

	jobs := make(chan handlerJob, s.QueueSize)
	if !s.enqueue(context.Background(), jobs, handlerJob{}) {
		t.Fatal("expected first job to enqueue")
	}
	if s.enqueue(context.Background(), jobs, handlerJob{}) {
		t.Fatal("expected second job to drop when queue is full")
	}
}

func TestEnqueueLogsWhenQueueFull(t *testing.T) {
	sink := &spySink{}
	s := NewServer("", &net.UDPAddr{})
	s.SetLogger(logr.New(sink))
	s.HandlerWorkers = 1
	s.QueueSize = 1
	s.setDefaults()

	jobs := make(chan handlerJob, s.QueueSize)
	if !s.enqueue(context.Background(), jobs, handlerJob{}) {
		t.Fatal("expected first job to enqueue")
	}
	if s.enqueue(context.Background(), jobs, handlerJob{}) {
		t.Fatal("expected second job to drop when queue is full")
	}
	if !sink.called {
		t.Fatal("expected queue drop to be logged")
	}
}

func TestHandleAppliesHandlerTimeout(t *testing.T) {
	timeout := 25 * time.Millisecond
	done := make(chan error, 1)
	s := NewServer("", &net.UDPAddr{})
	s.HandlerTimeout = timeout
	job := handlerJob{
		handler: recordingHandler{
			handle: func(ctx context.Context) {
				<-ctx.Done()
				done <- ctx.Err()
			},
		},
	}

	start := time.Now()
	s.handle(context.Background(), job)

	if elapsed := time.Since(start); elapsed < timeout {
		t.Fatalf("handler returned before timeout: elapsed %s, timeout %s", elapsed, timeout)
	}
	select {
	case err := <-done:
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("handler context error = %v, want %v", err, context.DeadlineExceeded)
		}
	default:
		t.Fatal("handler did not observe context cancellation")
	}
}

// TestServeFailsWhenSocketClosesWhileServing checks that a socket closed
// outside shutdown is an error, because Smee's errgroup stops only on an error.
func TestServeFailsWhenSocketClosesWhileServing(t *testing.T) {
	conn, done := startServing(t.Context(), t)
	if err := conn.Close(); err != nil {
		t.Fatalf("closing the server's socket: %v", err)
	}

	select {
	case err := <-done:
		if !errors.Is(err, net.ErrClosed) {
			t.Errorf("Serve() = %v, want an error wrapping %v", err, net.ErrClosed)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Serve did not return after its socket was closed")
	}
}

func TestServeReturnsNilWhenContextCancelled(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	_, done := startServing(ctx, t)
	cancel()

	select {
	case err := <-done:
		if err != nil {
			t.Errorf("Serve() = %v, want nil", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Serve did not return after its context was cancelled")
	}
}

// startServing runs Serve on an IPv6 loopback socket. It returns once a
// handler has received a packet, with the socket the server reads from and a
// channel that receives Serve's result.
func startServing(ctx context.Context, t *testing.T) (net.PacketConn, <-chan error) {
	t.Helper()

	probe, err := net.ListenUDP("udp6", &net.UDPAddr{IP: net.IPv6loopback, Port: 0})
	if err != nil {
		t.Skipf("IPv6 loopback is unavailable: %v", err)
	}
	addr := probe.LocalAddr().(*net.UDPAddr)
	// Bind the client while the probe holds the port, so the kernel can't give
	// the client the port the server is about to bind.
	client, err := net.ListenUDP("udp6", &net.UDPAddr{IP: net.IPv6loopback})
	probe.Close()
	if err != nil {
		t.Fatalf("binding the client: %v", err)
	}
	defer client.Close()

	conns := make(chan net.PacketConn, 1)
	s := NewServer("", addr, connHandler{conns: conns})

	done := make(chan error, 1)
	go func() { done <- s.Serve(ctx) }()

	msg, err := dhcpv6.NewMessage()
	if err != nil {
		t.Fatalf("building a DHCPv6 message: %v", err)
	}
	// Serve binds asynchronously, so resend until a packet gets through.
	tick := time.NewTicker(10 * time.Millisecond)
	defer tick.Stop()
	timeout := time.After(5 * time.Second)
	for {
		_, _ = client.WriteTo(msg.ToBytes(), addr)
		select {
		case conn := <-conns:
			return conn, done
		case err := <-done:
			t.Fatalf("Serve() = %v before handling a packet", err)
		case <-timeout:
			t.Fatal("Serve did not handle a packet")
		case <-tick.C:
		}
	}
}

// connHandler sends the socket of each packet it handles to conns, dropping it
// when conns is full.
type connHandler struct {
	conns chan<- net.PacketConn
}

func (h connHandler) Handle(_ context.Context, conn net.PacketConn, _ net.Addr, _ dhcpv6.DHCPv6) {
	select {
	case h.conns <- conn:
	default:
	}
}

type spySink struct {
	called bool
}

func (s *spySink) Init(logr.RuntimeInfo)          {}
func (s *spySink) Enabled(int) bool               { return true }
func (s *spySink) Info(int, string, ...any)       { s.called = true }
func (s *spySink) Error(error, string, ...any)    { s.called = true }
func (s *spySink) WithValues(...any) logr.LogSink { return s }
func (s *spySink) WithName(string) logr.LogSink   { return s }
