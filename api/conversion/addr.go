package conversion

import (
	"net/netip"

	v1alpha2 "github.com/tinkerbell/tinkerbell/api/v1alpha2/tinkerbell"
)

// NormalizeAddr returns ip in the form addresses are compared in: an
// IPv4-mapped IPv6 address becomes the IPv4 address it maps. Hardware holds an
// IPv4 address as IPv4, while a server that listens on both families sees an
// IPv4 client as IPv4-mapped IPv6.
func NormalizeAddr(ip netip.Addr) netip.Addr { return ip.Unmap() }

// NormalizeIP returns the text of ip in its normalized form, so that differently
// written forms of one address match. Unparsable values are kept as is.
func NormalizeIP(ip string) string {
	if addr, err := netip.ParseAddr(ip); err == nil {
		return NormalizeAddr(addr).String()
	}
	return ip
}

// IPConfigs returns the IPv4 and IPv6 configurations ipam holds, in that
// order, without the ones it does not set. ipam may be nil.
func IPConfigs(ipam *v1alpha2.IPAM) []*v1alpha2.IPConfig {
	if ipam == nil {
		return nil
	}
	var out []*v1alpha2.IPConfig
	for _, c := range []*v1alpha2.IPConfig{ipam.IPv4, ipam.IPv6} {
		if c != nil {
			out = append(out, c)
		}
	}
	return out
}

// IPConfigWithAddr returns the configuration of ipam whose address is ip, or
// nil. Both are compared normalized, and an address that does not parse
// matches nothing. ipam may be nil.
func IPConfigWithAddr(ipam *v1alpha2.IPAM, ip netip.Addr) *v1alpha2.IPConfig {
	if !ip.IsValid() {
		return nil
	}
	want := NormalizeAddr(ip)
	for _, c := range IPConfigs(ipam) {
		if got, err := netip.ParseAddr(c.Address); err == nil && NormalizeAddr(got) == want {
			return c
		}
	}
	return nil
}

// InterfaceHasIP reports whether the network interface ni has the address ip.
func InterfaceHasIP(ni v1alpha2.NetworkInterface, ip netip.Addr) bool {
	return IPConfigWithAddr(ni.IPAM, ip) != nil
}

// HardwareHasIP reports whether an interface of hw has the address ip.
func HardwareHasIP(hw *v1alpha2.Hardware, ip netip.Addr) bool {
	for _, ni := range hw.Spec.NetworkInterfaces {
		if InterfaceHasIP(ni, ip) {
			return true
		}
	}
	return false
}
