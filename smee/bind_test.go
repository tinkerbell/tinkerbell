package smee

import (
	"context"
	"net"
	"net/netip"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
)

// A misconfigured service must be caught before any listener runs. Reporting it
// afterwards skips g.Wait, leaving the services that did start holding their
// sockets behind the error.
func TestStartValidatesEveryServiceBeforeServing(t *testing.T) {
	syslogAddr := netip.MustParseAddr("127.0.0.1")
	probe, err := net.ListenUDP("udp4", net.UDPAddrFromAddrPort(netip.AddrPortFrom(syslogAddr, 0)))
	if err != nil {
		t.Fatal(err)
	}
	port := probe.LocalAddr().(*net.UDPAddr).AddrPort().Port()
	probe.Close()

	c := NewConfig(Config{})
	c.Backend = dhcpv6TestBackend{}
	c.DHCP.Enabled = false
	c.DHCPv6.Enabled = false
	c.Syslog = Syslog{Enabled: true, V4: Bind{Addr: syslogAddr, Port: port, Enabled: true}}
	// Enabled with no address, so planning this service fails.
	c.TFTP = TFTP{Enabled: true, V4: Bind{Port: 69, Enabled: true}}

	if err := c.Start(context.Background(), logr.Discard()); err == nil {
		t.Fatal("Start() = nil, want an error")
	}

	deadline := time.Now().Add(500 * time.Millisecond)
	for time.Now().Before(deadline) {
		conn, err := net.ListenUDP("udp4", net.UDPAddrFromAddrPort(netip.AddrPortFrom(syslogAddr, port)))
		if err != nil {
			t.Fatalf("syslog is still holding its socket after Start reported a configuration error: %v", err)
		}
		conn.Close()
	}
}

// readyChan closes when Ready is called. A second call panics, which catches
// Smee reporting more than once.
type readyChan chan struct{}

func (r readyChan) Ready() { close(r) }

// freeUDPPorts returns n distinct loopback ports that were free a moment ago.
// It holds every probe socket until all n are reserved, so the kernel can't
// hand out a port it just released twice.
func freeUDPPorts(t *testing.T, n int) (netip.Addr, []uint16) {
	t.Helper()
	addr := netip.MustParseAddr("127.0.0.1")
	probes := make([]*net.UDPConn, 0, n)
	defer func() {
		for _, p := range probes {
			p.Close()
		}
	}()
	ports := make([]uint16, 0, n)
	for range n {
		probe, err := net.ListenUDP("udp4", net.UDPAddrFromAddrPort(netip.AddrPortFrom(addr, 0)))
		if err != nil {
			t.Fatal(err)
		}
		probes = append(probes, probe)
		ports = append(ports, probe.LocalAddr().(*net.UDPAddr).AddrPort().Port())
	}
	return addr, ports
}

// Smee must report ready only once every socket is bound, since the readiness
// probe sends DHCP, TFTP and syslog traffic to the pod from then on.
func TestStartReportsReadyOnceEveryServiceIsBound(t *testing.T) {
	addr, ports := freeUDPPorts(t, 2)
	syslogAddr, syslogPort := addr, ports[0]
	tftpAddr, tftpPort := addr, ports[1]

	ready := make(readyChan)
	c := NewConfig(Config{})
	c.Backend = dhcpv6TestBackend{}
	c.DHCP.Enabled = false
	c.DHCPv6.Enabled = false
	c.Syslog = Syslog{Enabled: true, V4: Bind{Addr: syslogAddr, Port: syslogPort, Enabled: true}}
	c.TFTP = TFTP{Enabled: true, V4: Bind{Addr: tftpAddr, Port: tftpPort, Enabled: true}}
	c.Readiness = ready

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- c.Start(ctx, logr.Discard()) }()

	select {
	case <-ready:
	case err := <-done:
		cancel()
		t.Fatalf("Start() = %v before reporting ready", err)
	case <-time.After(5 * time.Second):
		cancel()
		t.Fatal("Start did not report ready")
	}

	for name, ap := range map[string]netip.AddrPort{
		"syslog": netip.AddrPortFrom(syslogAddr, syslogPort),
		"tftp":   netip.AddrPortFrom(tftpAddr, tftpPort),
	} {
		if conn, err := net.ListenUDP("udp4", net.UDPAddrFromAddrPort(ap)); err == nil {
			conn.Close()
			t.Errorf("%s socket is free after Ready, want it bound", name)
		}
	}

	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Errorf("Start() = %v, want nil", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Start did not return after its context was cancelled")
	}
}

// One service that cannot bind keeps Smee unready even though another bound.
func TestStartDoesNotReportReadyWhenAServiceFailsToBind(t *testing.T) {
	// Hold the syslog port for the whole test, so TFTP's port can't match it.
	syslogAddr := netip.MustParseAddr("127.0.0.1")
	held, err := net.ListenUDP("udp4", net.UDPAddrFromAddrPort(netip.AddrPortFrom(syslogAddr, 0)))
	if err != nil {
		t.Fatal(err)
	}
	defer held.Close()
	syslogPort := held.LocalAddr().(*net.UDPAddr).AddrPort().Port()
	tftpAddr, tftpPorts := freeUDPPorts(t, 1)
	tftpPort := tftpPorts[0]

	ready := make(readyChan)
	c := NewConfig(Config{})
	c.Backend = dhcpv6TestBackend{}
	c.DHCP.Enabled = false
	c.DHCPv6.Enabled = false
	c.Syslog = Syslog{Enabled: true, V4: Bind{Addr: syslogAddr, Port: syslogPort, Enabled: true}}
	c.TFTP = TFTP{Enabled: true, V4: Bind{Addr: tftpAddr, Port: tftpPort, Enabled: true}}
	c.Readiness = ready

	if err := c.Start(context.Background(), logr.Discard()); err == nil {
		t.Fatal("Start() = nil with the syslog port in use, want an error")
	}
	select {
	case <-ready:
		t.Error("Start reported ready although syslog could not bind")
	default:
	}
}

// With only HTTP services, Smee has no socket of its own to wait for.
func TestStartReportsReadyWithoutSockets(t *testing.T) {
	ready := make(readyChan)
	c := NewConfig(Config{})
	c.Backend = dhcpv6TestBackend{}
	c.DHCP.Enabled = false
	c.DHCPv6.Enabled = false
	c.Syslog.Enabled = false
	c.TFTP.Enabled = false
	c.IPXE.HTTPScriptServer.Enabled = true
	c.Readiness = ready

	if err := c.Start(context.Background(), logr.Discard()); err != nil {
		t.Fatalf("Start() = %v, want nil", err)
	}
	select {
	case <-ready:
	default:
		t.Error("Start did not report ready")
	}
}

func TestEnabledBinds(t *testing.T) {
	v4 := Bind{Addr: netip.MustParseAddr("192.0.2.1"), Port: 69, Enabled: true}
	v6 := Bind{Addr: netip.MustParseAddr("2001:db8::1"), Port: 69, Enabled: true}
	disabled := Bind{Addr: netip.MustParseAddr("192.0.2.1"), Port: 69}
	// An enabled family with no address is a misconfiguration, not a listener
	// to skip.
	portOnly := Bind{Port: 69, Enabled: true}

	tests := map[string]struct {
		v4      Bind
		v6      Bind
		want    []netip.AddrPort
		wantErr bool
	}{
		"dual stack": {
			v4: v4,
			v6: v6,
			want: []netip.AddrPort{
				netip.AddrPortFrom(v4.Addr, 69),
				netip.AddrPortFrom(v6.Addr, 69),
			},
		},
		"IPv4 only":                  {v4: v4, v6: Bind{}, want: []netip.AddrPort{netip.AddrPortFrom(v4.Addr, 69)}},
		"IPv6 only":                  {v4: Bind{}, v6: v6, want: []netip.AddrPort{netip.AddrPortFrom(v6.Addr, 69)}},
		"an address is not enough":   {v4: disabled, v6: Bind{}},
		"neither family enabled":     {},
		"enabled without an address": {v4: portOnly, wantErr: true},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			got, err := enabledBinds("test", tt.v4, tt.v6)
			if (err != nil) != tt.wantErr {
				t.Fatalf("enabledBinds() error = %v, wantErr %v", err, tt.wantErr)
			}
			if diff := cmp.Diff(tt.want, got, cmpopts.EquateComparable(netip.AddrPort{})); diff != "" {
				t.Errorf("enabledBinds mismatch (-want +got):\n%s", diff)
			}
		})
	}
}

func TestDHCPDNSDefaultsKeepsIPv4Only(t *testing.T) {
	c := NewConfig(Config{
		DHCP: DHCP{
			DefaultNameServers: []netip.Addr{
				netip.MustParseAddr("192.0.2.53"),
				netip.MustParseAddr("2001:db8::53"),
			},
			DefaultDomainSearchList: []string{"example.com"},
		},
	})

	got := c.dhcpDNSDefaults()
	if len(got.NameServers) != 1 || got.NameServers[0].String() != "192.0.2.53" {
		t.Errorf("NameServers = %v, want only 192.0.2.53", got.NameServers)
	}
	if diff := cmp.Diff([]string{"example.com"}, got.DomainSearch); diff != "" {
		t.Errorf("DomainSearch mismatch (-want +got):\n%s", diff)
	}
}
