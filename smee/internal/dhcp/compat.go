package dhcp

import (
	"net/netip"
	"net/url"
	"slices"
	"strings"

	"github.com/ccoveille/go-safecast/v2"
	"github.com/tinkerbell/tinkerbell/api/conversion"
	v1alpha1 "github.com/tinkerbell/tinkerbell/api/v1alpha1/tinkerbell"
	v1alpha2 "github.com/tinkerbell/tinkerbell/api/v1alpha2/tinkerbell"
)

// v1alpha1LeaseTime is the lease time Smee served a v1alpha1 interface whose
// lease_time does not fit in 32 bits.
const v1alpha1LeaseTime uint32 = 604800

// v1alpha1Compat is what Smee served Hardware created through v1alpha1 from,
// that its v1alpha2 form does not hold. The conversion keeps the v1alpha1 data
// in the conversion annotation, and the v1alpha1 view of the Hardware restores
// it: that view is what Smee read before it read v1alpha2.
type v1alpha1Compat struct {
	// facility is metadata.facility.facility_code, the facility kernel argument.
	// v1alpha2 has no facility.
	facility string
	// leaseTime is the interface's lease_time, when it sets one. v1alpha1 served
	// it over both DHCPv4 and DHCPv6, while the conversion keeps it for the
	// interface's address family only. An unset (or zero) lease_time gets the
	// v1alpha2 defaults, as v1alpha2 Hardware does: 604800 seconds over DHCPv4
	// (v1alpha1 served 0) and the default lifetime over DHCPv6.
	leaseTime *uint32
	// ipv6 is the interface's IPv6 address, as long as v1alpha2 holds none for
	// it. The conversion cannot carry an IPv6 address that has no prefix length
	// (v1alpha2 requires one with an address), which v1alpha1 never had.
	ipv6 netip.Addr
	// tftpServerName and bootFileName are the interface's explicit TFTP server
	// and boot file, as long as v1alpha2 holds neither. v1alpha2 takes both or
	// neither, which v1alpha1 did not require.
	tftpServerName, bootFileName string
	// osie is the interface's netboot.osie, as long as it still converts to the
	// Hardware's spec.osie. The conversion turns a base URL and file names
	// into URLs, filling in Smee's default file names and dropping a base URL
	// that has no path; Smee instead used its configured file names and the path
	// of its default OSIE URL. It is nil once spec.osie is changed.
	osie *OSIE
}

// v1alpha1CompatFor returns the v1alpha1 data of hw, and of its interface with
// MAC address mac, when hw was created through v1alpha1. Hardware created
// through v1alpha2 has none.
func v1alpha1CompatFor(hw *v1alpha2.Hardware, mac v1alpha2.MAC) (v1alpha1Compat, error) {
	if !conversion.CreatedThroughV1Alpha1(hw) {
		return v1alpha1Compat{}, nil
	}
	old, err := conversion.V1Alpha1View(hw)
	if err != nil {
		return v1alpha1Compat{}, err
	}

	c := v1alpha1Compat{}
	if m := old.Spec.Metadata; m != nil && m.Facility != nil {
		c.facility = m.Facility.FacilityCode
	}
	i := slices.IndexFunc(old.Spec.Interfaces, func(iface v1alpha1.Interface) bool {
		return iface.DHCP != nil && strings.EqualFold(iface.DHCP.MAC, string(mac))
	})
	if i < 0 {
		return c, nil
	}
	iface := old.Spec.Interfaces[i]

	if iface.DHCP.IP != nil {
		if a, err := netip.ParseAddr(iface.DHCP.IP.Address); err == nil && a.Is6() && !a.Is4In6() {
			c.ipv6 = a
		}
	}

	c.tftpServerName, c.bootFileName = iface.DHCP.TFTPServerName, iface.DHCP.BootFileName

	if iface.DHCP.LeaseTime > 0 {
		lease := v1alpha1LeaseTime
		if v, err := safecast.Convert[uint32](iface.DHCP.LeaseTime); err == nil {
			lease = v
		}
		c.leaseTime = &lease
	}

	if osieConvertsTo(iface, hw.Spec.OSIE) {
		o := OSIE{}
		if src := iface.Netboot.OSIE; src != nil {
			if b, err := url.Parse(src.BaseURL); err == nil {
				o.BaseURL = b
			}
			o.Kernel = src.Kernel
			o.Initrd = src.Initrd
			o.KernelParams = src.KernelParams
		}
		c.osie = &o
	}

	return c, nil
}

// osieConvertsTo reports whether the OSIE settings of the v1alpha1 interface
// iface convert to the OSIE settings of inst, the v1alpha2 instance. It asks the
// conversion itself, so that the two cannot disagree.
func osieConvertsTo(iface v1alpha1.Interface, osie *v1alpha2.OSIE) bool {
	if iface.Netboot == nil {
		return false
	}
	probe := &v1alpha1.Hardware{Spec: v1alpha1.HardwareSpec{Interfaces: []v1alpha1.Interface{*iface.DeepCopy()}}}
	converted := &v1alpha2.Hardware{}
	if err := probe.ConvertTo(converted); err != nil {
		return false
	}
	return sameOSIE(osieOf(converted.Spec.OSIE), osieOf(osie))
}

func osieOf(osie *v1alpha2.OSIE) v1alpha2.OSIE {
	if osie == nil {
		return v1alpha2.OSIE{}
	}
	return *osie
}

// sameOSIE compares the settings that locate and start the OSIE.
func sameOSIE(a, b v1alpha2.OSIE) bool {
	return a.KernelURL == b.KernelURL && a.InitrdURL == b.InitrdURL && slices.Equal(a.KernelParams, b.KernelParams)
}
