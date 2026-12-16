package conversion

import (
	"net/netip"
	"testing"

	v1alpha2 "github.com/tinkerbell/tinkerbell/api/v1alpha2/tinkerbell"
)

func TestNormalizeIP(t *testing.T) {
	for in, want := range map[string]string{
		"192.168.1.1":        "192.168.1.1",
		"::ffff:192.168.1.1": "192.168.1.1",
		"2001:DB8:0:0::1":    "2001:db8::1",
		"not an address":     "not an address",
		"":                   "",
	} {
		if got := NormalizeIP(in); got != want {
			t.Errorf("NormalizeIP(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestIPAddressMatching(t *testing.T) {
	v4 := &v1alpha2.IPConfig{Address: "192.168.1.1"}
	v6 := &v1alpha2.IPConfig{Address: "2001:DB8:0::1"}
	mapped := &v1alpha2.IPConfig{Address: "::ffff:10.0.0.1"}
	hw := &v1alpha2.Hardware{Spec: v1alpha2.HardwareSpec{NetworkInterfaces: v1alpha2.NetworkInterfaces{
		"00:00:00:00:00:01": {IPAM: &v1alpha2.IPAM{IPv4: v4, IPv6: v6}},
		"00:00:00:00:00:02": {IPAM: &v1alpha2.IPAM{IPv6: mapped}},
		"00:00:00:00:00:03": {IPAM: &v1alpha2.IPAM{IPv4: &v1alpha2.IPConfig{Address: "bogus"}}},
		"00:00:00:00:00:04": {},
	}}}

	if got := IPConfigs(nil); got != nil {
		t.Errorf("IPConfigs(nil) = %v", got)
	}
	if got := IPConfigs(&v1alpha2.IPAM{IPv6: v6}); len(got) != 1 || got[0] != v6 {
		t.Errorf("IPConfigs = %v", got)
	}

	tests := map[string]struct {
		ip   string
		want *v1alpha2.IPConfig
	}{
		"IPv4":                      {"192.168.1.1", v4},
		"IPv4 as IPv4-mapped IPv6":  {"::ffff:192.168.1.1", v4},
		"IPv6 written differently":  {"2001:db8::1", v6},
		"mapped address as IPv4":    {"10.0.0.1", mapped},
		"mapped address as mapped":  {"::ffff:10.0.0.1", mapped},
		"other":                     {"192.168.1.2", nil},
		"the unparsable stored one": {"0.0.0.0", nil},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			ip := netip.MustParseAddr(tt.ip)
			if tt.want == nil {
				if HardwareHasIP(hw, ip) {
					t.Error("HardwareHasIP = true")
				}
				return
			}
			if !HardwareHasIP(hw, ip) {
				t.Error("HardwareHasIP = false")
			}
			found := false
			for _, ni := range hw.Spec.NetworkInterfaces {
				if IPConfigWithAddr(ni.IPAM, ip) == tt.want {
					found = InterfaceHasIP(ni, ip)
				}
			}
			if !found {
				t.Error("no interface returned the configuration")
			}
		})
	}
	if HardwareHasIP(hw, netip.Addr{}) || IPConfigWithAddr(nil, netip.MustParseAddr("192.168.1.1")) != nil {
		t.Error("an invalid address or no IPAM must match nothing")
	}
}
