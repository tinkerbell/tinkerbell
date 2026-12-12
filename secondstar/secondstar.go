package secondstar

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"os"
	"time"

	gssh "github.com/gliderlabs/ssh"
	"github.com/go-logr/logr"
	"github.com/tinkerbell/tinkerbell/pkg/data"
	"github.com/tinkerbell/tinkerbell/pkg/listener"
	"github.com/tinkerbell/tinkerbell/secondstar/internal"
	"golang.org/x/crypto/ssh"
	"golang.org/x/sync/errgroup"
)

type Reader interface {
	FilterBMCMachine(ctx context.Context, opts data.HardwareFilter) (*data.BMCMachine, error)
}

type Config struct {
	// V4 and V6 are the per-family listen addresses.
	V4           listener.Bind
	V6           listener.Bind
	HostKey      ssh.Signer
	IPMITOOLPath string
	IdleTimeout  time.Duration
	Backend      Reader
}

func (c *Config) Start(ctx context.Context, log logr.Logger) error {
	var addrPorts []netip.AddrPort
	for _, b := range []listener.Bind{c.V4, c.V6} {
		if !b.Enabled {
			continue
		}
		// Port 0 binds an ephemeral port, which no machine can be told to reach.
		if b.Port == 0 {
			return fmt.Errorf("secondstar %s is enabled but has no bind port", b.Addr)
		}
		addrPorts = append(addrPorts, b.AddrPort())
	}
	if len(addrPorts) == 0 {
		return errors.New("secondstar has no enabled IPv4 or IPv6 listener")
	}

	// Bind every family before serving any of them so a later bind failure
	// cannot leave an already started server running after Start returns.
	var listeners []net.Listener
	for _, addrPort := range addrPorts {
		lis, err := listener.TCP(ctx, addrPort.Addr(), int(addrPort.Port()))
		if err != nil {
			closeListeners(listeners)
			return err
		}
		listeners = append(listeners, lis)
	}

	hostKey := c.HostKey
	if hostKey == nil {
		// One generated key, so both families present the same SSH identity.
		var err error
		if hostKey, err = generateHostKey(); err != nil {
			closeListeners(listeners)
			return err
		}
	}

	// One store for every family, so a session arriving over the other family
	// attaches to the running SOL session instead of starting a second one.
	handler := internal.Handler(log, internal.NewKeyValueStore(), c.IPMITOOLPath)
	pubkeyAuth := internal.PubkeyAuth(c.Backend, log)

	g, ctx := errgroup.WithContext(ctx)
	for _, lis := range listeners {
		server := &gssh.Server{
			Handler:          handler,
			PublicKeyHandler: pubkeyAuth,
			Banner:           "Second star to the right and straight on 'til morning\n[Use ~. to disconnect]\n",
			IdleTimeout:      c.IdleTimeout,
		}
		server.AddHostKey(hostKey)

		log.Info("starting ssh server", "addrPort", lis.Addr().String())

		g.Go(func() error { return serve(ctx, log, server, lis) })
	}

	return g.Wait()
}

// serve runs server on lis until ctx is done. Only ctx ending shuts the server
// down on purpose, so a listener that closes while ctx is live is an error:
// returning nil would leave the process running without this listener.
func serve(ctx context.Context, log logr.Logger, server *gssh.Server, lis net.Listener) error {
	addr := lis.Addr().String()
	// gliderlabs/ssh clears the server's done channel when it registers a
	// listener into an empty set, so a Shutdown that wins the race against
	// Serve leaves Accept with nothing left to stop it.
	if ctx.Err() != nil {
		return lis.Close()
	}

	go func() {
		<-ctx.Done()
		log.Info("shutting down ssh server", "addrPort", addr)
		// ctx is done by now, so only its values carry over.
		shutdownCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		if err := server.Shutdown(shutdownCtx); err != nil {
			log.Error(err, "error shutting down ssh server")
		}
		// Shutdown only closes listeners the server has registered.
		_ = lis.Close()
	}()

	err := server.Serve(lis)
	if ctx.Err() != nil && (errors.Is(err, gssh.ErrServerClosed) || errors.Is(err, net.ErrClosed)) {
		return nil
	}
	return fmt.Errorf("ssh server on %s stopped: %w", addr, err)
}

func closeListeners(listeners []net.Listener) {
	for _, lis := range listeners {
		_ = lis.Close()
	}
}

// generateHostKey matches the key gliderlabs/ssh generates when none is set.
func generateHostKey() (ssh.Signer, error) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		return nil, fmt.Errorf("error generating host key: %w", err)
	}

	return ssh.NewSignerFromKey(key)
}

// HostKeyFrom reads a host key from a file and returns a signer.
func HostKeyFrom(filePath string) (ssh.Signer, error) {
	hostKey, err := os.ReadFile(filePath)
	if err != nil {
		return nil, fmt.Errorf("error reading host key: %w", err)
	}
	signer, err := ssh.ParsePrivateKey(hostKey)
	if err != nil {
		return nil, fmt.Errorf("error parsing host key: %w", err)
	}

	return signer, nil
}
