// Package server provides an HTTP/HTTPS server for Tinkerbell.
package server

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"time"

	"github.com/go-logr/logr"
	"github.com/tinkerbell/tinkerbell/pkg/listener"
	"golang.org/x/sync/errgroup"
)

const (
	// DefaultReadTimeout is the maximum duration for reading the entire request.
	DefaultReadTimeout = 30 * time.Second
	// DefaultReadHeaderTimeout is the maximum duration for reading request headers.
	DefaultReadHeaderTimeout = 10 * time.Second
	// DefaultWriteTimeout is the maximum duration before timing out writes of the response.
	DefaultWriteTimeout = 30 * time.Second
	// DefaultIdleTimeout is the maximum duration for keep-alive connections.
	DefaultIdleTimeout = 120 * time.Second
	// DefaultShutdownTimeout is the maximum duration for graceful shutdown.
	DefaultShutdownTimeout = 30 * time.Second
	// DefaultMaxHeaderBytes is the maximum size of request headers.
	DefaultMaxHeaderBytes = 1 << 20 // 1 MB
)

// Listener is the address and ports for one IP family.
type Listener struct {
	Addr      netip.Addr
	HTTPPort  int
	HTTPSPort int
	// HTTPHandler, when set, serves this family's HTTP port instead of the
	// handler passed to Serve. The HTTP to HTTPS redirect embeds a port, so it
	// must be built per family.
	HTTPHandler http.Handler
	// HTTPSHandler, when set, serves this family's HTTPS port instead of the
	// handler passed to Serve.
	HTTPSHandler http.Handler
	// Enabled reports whether this family is served. It is explicit so that an
	// address left unset by mistake is an error instead of a missing listener.
	Enabled bool
}

// Config is the configuration for the HTTP/HTTPS server.
type Config struct {
	// V4 and V6 are the per-family listen addresses and ports.
	V4 Listener
	V6 Listener
	// GetCertificate returns the certificate to serve for a TLS handshake. It is
	// called for every handshake, so it can return a renewed certificate
	// without a restart. Must be provided to enable the HTTPS server.
	GetCertificate func(*tls.ClientHelloInfo) (*tls.Certificate, error)
	// ReadTimeout is the maximum duration for reading the entire request.
	ReadTimeout time.Duration
	// ReadHeaderTimeout is the maximum duration for reading request headers.
	ReadHeaderTimeout time.Duration
	// WriteTimeout is the maximum duration before timing out writes of the response.
	WriteTimeout time.Duration
	// IdleTimeout is the maximum duration for keep-alive connections.
	IdleTimeout time.Duration
	// MaxHeaderBytes is the maximum size of request headers.
	MaxHeaderBytes int
	// ShutdownTimeout is the maximum duration for graceful shutdown.
	ShutdownTimeout time.Duration
}

// Option configures a Config.
type Option func(*Config)

// NewConfig returns a Config with sensible defaults, modified by the given options.
func NewConfig(opts ...Option) *Config {
	cfg := &Config{
		ReadTimeout:       DefaultReadTimeout,
		ReadHeaderTimeout: DefaultReadHeaderTimeout,
		WriteTimeout:      DefaultWriteTimeout,
		IdleTimeout:       DefaultIdleTimeout,
		MaxHeaderBytes:    DefaultMaxHeaderBytes,
		ShutdownTimeout:   DefaultShutdownTimeout,
	}
	for _, opt := range opts {
		opt(cfg)
	}

	return cfg
}

func (c *Config) setDefaults() {
	if c.ReadTimeout == 0 {
		c.ReadTimeout = DefaultReadTimeout
	}
	if c.ReadHeaderTimeout == 0 {
		c.ReadHeaderTimeout = DefaultReadHeaderTimeout
	}
	if c.WriteTimeout == 0 {
		c.WriteTimeout = DefaultWriteTimeout
	}
	if c.IdleTimeout == 0 {
		c.IdleTimeout = DefaultIdleTimeout
	}
	if c.MaxHeaderBytes == 0 {
		c.MaxHeaderBytes = DefaultMaxHeaderBytes
	}
	if c.ShutdownTimeout == 0 {
		c.ShutdownTimeout = DefaultShutdownTimeout
	}
}

// Serve starts an HTTP server, and optionally an HTTPS server, for every
// configured address family and blocks until ctx is cancelled. It performs a
// graceful shutdown when ctx is cancelled.
func (c *Config) Serve(ctx context.Context, log logr.Logger, httpHandler http.Handler, httpsHandler http.Handler) error {
	c.setDefaults()
	g, ctx := errgroup.WithContext(ctx)

	serveHTTPS := c.GetCertificate != nil && httpsHandler != nil
	families := []struct {
		family   string
		listener Listener
	}{{"IPv4", c.V4}, {"IPv6", c.V6}}
	// Validated before anything starts: returning once a server is running would
	// skip g.Wait and leave that server serving behind the error.
	for _, fl := range families {
		if !fl.listener.Enabled {
			continue
		}
		if !fl.listener.Addr.IsValid() {
			return fmt.Errorf("http server %s is enabled but has no bind address", fl.family)
		}
		// Port 0 binds an ephemeral port, which nothing can be told to reach.
		if httpHandler != nil && fl.listener.HTTPPort == 0 {
			return fmt.Errorf("http server %s is enabled but has no HTTP port", fl.family)
		}
		if serveHTTPS && fl.listener.HTTPSPort == 0 {
			return fmt.Errorf("http server %s is enabled but has no HTTPS port", fl.family)
		}
	}

	var started int
	for _, fl := range families {
		l := fl.listener
		if !l.Enabled {
			continue
		}
		if httpHandler != nil {
			h := httpHandler
			if l.HTTPHandler != nil {
				h = l.HTTPHandler
			}
			g.Go(func() error {
				return c.doServe(ctx, log, l.Addr, l.HTTPPort, h, nil)
			})
			started++
		}
		if serveHTTPS {
			hs := httpsHandler
			if l.HTTPSHandler != nil {
				hs = l.HTTPSHandler
			}
			g.Go(func() error {
				return c.doServe(ctx, log.WithValues("server", "https"), l.Addr, l.HTTPSPort, hs, c.TLSConfig())
			})
			started++
		}
	}

	if started == 0 {
		log.Info("no HTTP listeners configured, skipping HTTP server")
		return nil
	}

	if err := g.Wait(); err != nil {
		return fmt.Errorf("http server error: %w", err)
	}

	return nil
}

// TLSConfig returns the TLS config of the HTTPS server. It must not set
// Certificates: crypto/tls serves those instead of calling GetCertificate when
// a client sends no server name, as clients that connect by IP address do.
func (c *Config) TLSConfig() *tls.Config {
	return &tls.Config{
		MinVersion:     tls.VersionTLS12,
		GetCertificate: c.GetCertificate,
	}
}

func (c *Config) doServe(ctx context.Context, log logr.Logger, bindAddr netip.Addr, port int, handler http.Handler, tlsCfg *tls.Config) error {
	l, err := listener.TCP(ctx, bindAddr, port)
	if err != nil {
		return err
	}
	return c.serveListener(ctx, log, l, handler, tlsCfg)
}

// serveListener serves handler on l, over TLS if tlsCfg is not nil, until ctx
// is cancelled. It closes l.
func (c *Config) serveListener(ctx context.Context, log logr.Logger, l net.Listener, handler http.Handler, tlsCfg *tls.Config) error {
	addr := l.Addr().String()

	server := &http.Server{
		Addr:              addr,
		Handler:           handler,
		ReadTimeout:       c.ReadTimeout,
		ReadHeaderTimeout: c.ReadHeaderTimeout,
		WriteTimeout:      c.WriteTimeout,
		IdleTimeout:       c.IdleTimeout,
		MaxHeaderBytes:    c.MaxHeaderBytes,
		ErrorLog:          slog.NewLogLogger(logr.ToSlogHandler(log), slog.Level(-log.GetV())),
		TLSConfig:         tlsCfg,
	}

	errCh := make(chan error, 1)
	go func() {
		var err error
		if tlsCfg != nil {
			// The certificate comes from TLSConfig.GetCertificate.
			err = server.ServeTLS(l, "", "")
		} else {
			err = server.Serve(l)
		}
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
		}
	}()

	select {
	case err := <-errCh:
		return err
	case <-ctx.Done():
		log.Info("shutting down http server", "addr", addr)
		shutdownCtx, cancel := context.WithTimeout(context.Background(), c.ShutdownTimeout)
		defer cancel()
		if err := server.Shutdown(shutdownCtx); err != nil {
			_ = server.Close()
			if errors.Is(err, context.DeadlineExceeded) {
				return fmt.Errorf("timed out waiting for graceful shutdown: %w", err)
			}
			if errors.Is(err, http.ErrServerClosed) {
				return nil
			}
			return fmt.Errorf("server shutdown error: %w", err)
		}
		// A Serve failure that raced the cancellation is still a failure.
		select {
		case err := <-errCh:
			return err
		default:
		}
		return nil
	}
}
