package tinkerbell

import (
	"encoding/json"
	"fmt"
	"maps"
	"net"
	"net/netip"
	"net/url"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/tinkerbell/tinkerbell/api/internal/convert"
	"github.com/tinkerbell/tinkerbell/api/v1alpha1/bmc"
	"sigs.k8s.io/controller-runtime/pkg/conversion"

	v1alpha2 "github.com/tinkerbell/tinkerbell/api/v1alpha2/tinkerbell"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

const (
	// defaultKernel and defaultInitrd are the OSIE file names Smee uses when a
	// v1alpha1 Hardware sets an OSIE base URL but no file names. iPXE expands
	// ${arch} itself.
	defaultKernel = "vmlinuz-${arch}"
	defaultInitrd = "initramfs-${arch}"

	maxUint32 = 1<<32 - 1
)

var (
	macRE      = regexp.MustCompile(`^([0-9a-f]{2}:){5}([0-9a-f]{2})$`)
	hostnameRE = regexp.MustCompile(`^[a-zA-Z0-9]([a-zA-Z0-9-]{0,61}[a-zA-Z0-9])?(\.[a-zA-Z0-9]([a-zA-Z0-9-]{0,61}[a-zA-Z0-9])?)*$`)
	rpiSerial  = regexp.MustCompile(`^([0-9a-f]{8}|[0-9a-f]{16})$`)
	refKeyRE   = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
)

// hardwareV1Status is the v1alpha1 Hardware status data v1alpha2 cannot represent.
type hardwareV1Status struct {
	State HardwareState `json:"state,omitempty"`
}

// hardwareV2Status is the v1alpha2 Hardware status data v1alpha1 cannot represent.
type hardwareV2Status struct {
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// ConvertTo converts the Hardware to the hub version, v1alpha2.
//
// v1alpha2 holds less than v1alpha1 in places (one VLAN, IP literals only, absolute OSIE URLs, ...). A
// v1alpha1 value that has no valid v1alpha2 form is left out of the result and survives only in the
// conversion annotation, which converts back to it exactly while the v1alpha2 spec is unchanged.
func (hw *Hardware) ConvertTo(dstRaw conversion.Hub) error {
	src := hw
	dst, ok := dstRaw.(*v1alpha2.Hardware)
	if !ok {
		return fmt.Errorf("converting Hardware to the hub: got %T, want *v1alpha2.Hardware", dstRaw)
	}
	dst.ObjectMeta = *src.ObjectMeta.DeepCopy()
	dst.SetGroupVersionKind(v1alpha2.GroupVersion.WithKind("Hardware"))

	var hub convert.Stash[v1alpha2.HardwareSpec, hardwareV2Status]
	found, err := convert.TakeStash(src, dst, convert.AnnotationV1Alpha2, &hub)
	if err != nil {
		return err
	}
	convert.DropAnnotation(dst, convert.AnnotationV1Alpha1)

	mapped := hardwareSpecToV2(src.Spec, src.Namespace)
	dst.Spec = mapped
	if found {
		h, err := convert.HashOf(src.Spec)
		if err != nil {
			return err
		}
		if h == hub.SpecHash {
			dst.Spec = hub.Spec
			refillHardwareV2(&dst.Spec, mapped)
		} else {
			restoreHardwareV2(&dst.Spec, hub.Spec)
			applyUEFIToFirmware(&dst.Spec, src.Spec)
		}
		dst.Status.Conditions = hub.Status.Conditions
	}
	if src.Status.Attributes != nil {
		if err := convert.JSONCopy(src.Status.Attributes, &dst.Status.Attributes); err != nil {
			return fmt.Errorf("converting Hardware status attributes: %w", err)
		}
	}

	h, err := convert.HashOf(dst.Spec)
	if err != nil {
		return err
	}
	return convert.PutStash(dst, convert.AnnotationV1Alpha1, convert.NewStash(stripHardwareV1(src.Spec), h, hardwareV1Status{State: src.Status.State}))
}

// ConvertFrom converts the hub version, v1alpha2, to this Hardware.
func (hw *Hardware) ConvertFrom(srcRaw conversion.Hub) error {
	dst := hw
	src, ok := srcRaw.(*v1alpha2.Hardware)
	if !ok {
		return fmt.Errorf("converting Hardware from the hub: got %T, want *v1alpha2.Hardware", srcRaw)
	}
	dst.ObjectMeta = *src.ObjectMeta.DeepCopy()
	dst.SetGroupVersionKind(GroupVersion.WithKind("Hardware"))

	var spoke convert.Stash[HardwareSpec, hardwareV1Status]
	found, err := convert.TakeStash(src, dst, convert.AnnotationV1Alpha1, &spoke)
	if err != nil {
		return err
	}
	convert.DropAnnotation(dst, convert.AnnotationV1Alpha2)

	mapped := hardwareSpecToV1(src.Spec)
	dst.Spec = mapped
	if found {
		h, err := convert.HashOf(src.Spec)
		if err != nil {
			return err
		}
		if h == spoke.SpecHash {
			dst.Spec = spoke.Spec
			refillHardwareV1(&dst.Spec, mapped)
		} else {
			restoreHardwareV1(&dst.Spec, spoke.Spec, src.Spec)
		}
		dst.Status.State = spoke.Status.State
	}
	if src.Status.Attributes != nil {
		if err := convert.JSONCopy(src.Status.Attributes, &dst.Status.Attributes); err != nil {
			return fmt.Errorf("converting Hardware status attributes: %w", err)
		}
	}

	h, err := convert.HashOf(dst.Spec)
	if err != nil {
		return err
	}
	return convert.PutStash(dst, convert.AnnotationV1Alpha2, convert.NewStash(stripHardwareV2(src.Spec), h, hardwareV2Status{Conditions: src.Status.Conditions}))
}

// hardwareSpecToV2 maps every v1alpha1 field that has a valid v1alpha2 equivalent. namespace is the
// Hardware's: v1alpha2 references and credentials are always in it.
func hardwareSpecToV2(s HardwareSpec, namespace string) v1alpha2.HardwareSpec {
	d := v1alpha2.HardwareSpec{References: referencesToV2(s.References, namespace)}
	if s.AgentID != "" {
		d.Agent = &v1alpha2.Agent{ID: s.AgentID}
	}
	if s.Auto.EnrollmentEnabled {
		d.Workflows = &v1alpha2.HardwareWorkflows{EnrollmentEnabled: convert.Ptr(true)}
	}
	seenDevice := map[string]bool{}
	for _, disk := range s.Disks {
		name := disk.Device
		if name == "" {
			continue
		}
		if !strings.HasPrefix(name, "/dev/") {
			name = "/dev/" + name
		}
		if !seenDevice[name] {
			seenDevice[name] = true
			d.StorageDevices = append(d.StorageDevices, v1alpha2.StorageDevice{Name: name})
		}
	}

	inst := v1alpha2.Instance{UserData: convert.CopyPtr(s.UserData), VendorData: convert.CopyPtr(s.VendorData)}
	osie := v1alpha2.OSIE{}
	if m := s.Metadata; m != nil {
		if m.Instance != nil {
			inst.LookupID = m.Instance.ID
		}
		for _, f := range m.OSIEFiles {
			osie.Files = append(osie.Files, v1alpha2.OSIEFile{Path: f.Path, Contents: f.Contents, Mode: f.Mode})
		}
	}

	arch := ""
	for _, iface := range s.Interfaces {
		mac, ni, ok := interfaceToV2(iface)
		if !ok {
			continue
		}
		if d.NetworkInterfaces == nil {
			d.NetworkInterfaces = v1alpha2.NetworkInterfaces{}
		}
		d.NetworkInterfaces[mac] = ni
		if arch == "" {
			arch = iface.DHCP.Arch
		}
		mergeOSIE(&osie, interfaceOSIE(iface))
	}
	if !reflect.DeepEqual(osie, v1alpha2.OSIE{}) {
		d.OSIE = &osie
	}
	if !reflect.DeepEqual(inst, v1alpha2.Instance{}) {
		d.Instance = &inst
	}

	platform := v1alpha2.Platform{Arch: normalizeArch(arch)}
	if mode, known := v1FirmwareMode(s); known && mode == v1alpha2.FirmwareInterfaceBIOS && biosAllowed(platform.Arch) {
		platform.Firmware = v1alpha2.FirmwareInterfaceBIOS
	}
	if platform != (v1alpha2.Platform{}) {
		d.Platform = &platform
	}
	return d
}

// normalizeArch returns the v1alpha2 spelling of a v1alpha1 dhcp.arch, or "" (x86_64, the v1alpha2
// default) for the ones v1alpha2 has no name for.
func normalizeArch(a string) string {
	switch a = strings.ToLower(a); a {
	case "x86_64", "amd64", "aarch64", "arm64":
		return a
	}
	return ""
}

// biosAllowed reports whether v1alpha2 accepts firmware BIOS with arch.
func biosAllowed(arch string) bool { return arch != "aarch64" && arch != "arm64" }

// interfaceToV2 maps a v1alpha1 interface. Interfaces without a (valid) MAC address have no
// v1alpha2 representation; they survive in the conversion annotation.
func interfaceToV2(iface Interface) (v1alpha2.MAC, v1alpha2.NetworkInterface, bool) {
	dh := iface.DHCP
	if dh == nil || !macRE.MatchString(strings.ToLower(dh.MAC)) {
		return "", v1alpha2.NetworkInterface{}, false
	}
	ni := v1alpha2.NetworkInterface{IPAM: ipamToV2(dh), DHCP: dhcpToV2(iface), Netboot: netbootToV2(iface)}
	return v1alpha2.MAC(strings.ToLower(dh.MAC)), ni, true
}

func ipamToV2(dh *DHCP) *v1alpha2.IPAM {
	v6 := isV6(dh.IP)
	v4cfg, v6cfg := &v1alpha2.IPConfig{}, &v1alpha2.IPConfig{}
	own := v4cfg
	if v6 {
		own = v6cfg
	}
	if dh.DomainName != "" {
		own.DomainSearchList = []string{dh.DomainName}
	}
	if ip := dh.IP; ip != nil {
		if addr, ok := parseAddr(ip.Address, v6); ok {
			// v1alpha2 requires a prefix with an address. Without one, the whole ip stays in the stash.
			if prefix := parsePrefix(ip.Netmask, v6); prefix > 0 {
				own.Address, own.Prefix = addr.String(), prefix
			}
		}
		if gw, ok := parseAddr(ip.Gateway, v6); ok && gatewayAllowed(own, gw) {
			own.Gateway = gw.String()
		}
	}
	for _, s := range dh.NameServers {
		if a, err := netip.ParseAddr(s); err == nil {
			cfg := cfgFor(a, v4cfg, v6cfg)
			cfg.Nameservers = append(cfg.Nameservers, v1alpha2.Nameserver(a.String()))
		}
	}
	for _, s := range dh.TimeServers {
		if a, err := netip.ParseAddr(s); err == nil {
			cfg := cfgFor(a, v4cfg, v6cfg)
			cfg.NTPServers = append(cfg.NTPServers, v1alpha2.Timeserver(a.String()))
		}
	}
	for _, r := range dh.ClasslessStaticRoutes {
		router, err := netip.ParseAddr(r.Router)
		dest, err2 := netip.ParsePrefix(r.DestinationDescriptor)
		if err != nil || err2 != nil || router.Is6() != dest.Addr().Is6() {
			continue
		}
		cfg := cfgFor(router, v4cfg, v6cfg)
		cfg.ClasslessStaticRoutes = append(cfg.ClasslessStaticRoutes, v1alpha2.ClasslessStaticRoute{DestinationDescriptor: r.DestinationDescriptor, Router: r.Router})
	}
	ipam := v1alpha2.IPAM{}
	if hostnameRE.MatchString(dh.Hostname) {
		ipam.Hostname = convert.Ptr(dh.Hostname)
	}
	if v := parseVLAN(dh.VLANID); v > 0 {
		ipam.VLANID = convert.Ptr(v)
	}
	if !reflect.DeepEqual(*v4cfg, v1alpha2.IPConfig{}) {
		ipam.IPv4 = v4cfg
	}
	if !reflect.DeepEqual(*v6cfg, v1alpha2.IPConfig{}) {
		ipam.IPv6 = v6cfg
	}
	if reflect.DeepEqual(ipam, v1alpha2.IPAM{}) {
		return nil
	}
	return &ipam
}

func dhcpToV2(iface Interface) *v1alpha2.DHCP {
	dh := iface.DHCP
	d4, d6 := &v1alpha2.DHCPv4{}, &v1alpha2.DHCPv6{}
	if iface.DisableDHCP {
		// v1alpha1 disableDhcp turns off DHCP for the interface in both families.
		d4.Disabled, d6.Disabled = convert.Ptr(true), convert.Ptr(true)
	}
	if dh.LeaseTime > 0 && dh.LeaseTime <= maxUint32 {
		if isV6(dh.IP) {
			d6.ValidLifetimeSeconds = convert.Ptr(dh.LeaseTime)
		} else {
			d4.LeaseTimeSeconds = convert.Ptr(dh.LeaseTime)
		}
	}
	out := v1alpha2.DHCP{}
	if !reflect.DeepEqual(*d4, v1alpha2.DHCPv4{}) {
		out.IPv4 = d4
	}
	if !reflect.DeepEqual(*d6, v1alpha2.DHCPv6{}) {
		out.IPv6 = d6
	}
	if out == (v1alpha2.DHCP{}) {
		return nil
	}
	return &out
}

func netbootToV2(iface Interface) *v1alpha2.Netboot {
	nb := v1alpha2.Netboot{}
	if n := iface.Netboot; n == nil {
		// v1alpha1 serves no netboot options to an interface without netboot data.
		nb.Disabled = convert.Ptr(true)
	} else {
		// v1alpha1 netboots only when allowPXE is explicitly true.
		if n.AllowPXE == nil || !*n.AllowPXE {
			nb.Disabled = convert.Ptr(true)
		}
		nb.IPXE = ipxeToV2(n.IPXE)
		if n.PXELINUX != nil {
			nb.PXELINUX = &v1alpha2.PXELINUX{Config: n.PXELINUX.Config}
		}
		if r := n.RPI; r != nil && rpiSerial.MatchString(strings.ToLower(r.SerialNum)) {
			nb.RPI = &v1alpha2.RPI{ConfigTxt: r.ConfigTxt, FirmwarePath: r.FirmwarePath, SerialNumber: strings.ToLower(r.SerialNum)}
		}
	}
	// v1alpha2 requires both or neither.
	if dh := iface.DHCP; dh.TFTPServerName != "" && dh.BootFileName != "" {
		nb.IPv4 = &v1alpha2.Netbootv4{TFTPServerName: dh.TFTPServerName, BootFileName: dh.BootFileName}
	}
	return &nb
}

// ipxeToV2 maps iPXE settings; v1alpha2 takes a script that starts with #!ipxe or a tftp, http or
// https URL, not both.
func ipxeToV2(i *IPXE) *v1alpha2.IPXE {
	if i == nil {
		return nil
	}
	out := v1alpha2.IPXE{Binary: i.Binary}
	if strings.HasPrefix(i.Contents, "#!ipxe") {
		out.Script = i.Contents
	} else if urlSchemeIn(i.URL, "tftp", "http", "https") && len(i.URL) <= 2048 {
		out.URL = i.URL
	}
	if out == (v1alpha2.IPXE{}) {
		return nil
	}
	return &out
}

// cfgFor returns the IPConfig of a's family.
func cfgFor(a netip.Addr, v4, v6 *v1alpha2.IPConfig) *v1alpha2.IPConfig {
	if a.Is4() || a.Is4In6() {
		return v4
	}
	return v6
}

// parseAddr parses s as an IP literal of the family wanted.
func parseAddr(s string, v6 bool) (netip.Addr, bool) {
	a, err := netip.ParseAddr(s)
	if err != nil || a.Zone() != "" || a.Is4In6() || a.Is6() != v6 {
		return netip.Addr{}, false
	}
	return a, true
}

// gatewayAllowed reports whether v1alpha2 accepts gw next to cfg's address and prefix: it must be in
// the subnet, or for IPv6 link-local.
func gatewayAllowed(cfg *v1alpha2.IPConfig, gw netip.Addr) bool {
	if cfg.Address == "" {
		return true
	}
	if gw.Is6() && gw.IsLinkLocalUnicast() {
		return true
	}
	addr, err := netip.ParseAddr(cfg.Address)
	if err != nil {
		return true
	}
	p, err := addr.Prefix(int(cfg.Prefix))
	return err == nil && p.Contains(gw)
}

// parseVLAN returns the first VLAN of a v1alpha1 vlan_id, which may be a comma-separated list, or 0
// when v1alpha2 cannot hold it (1 to 4094).
func parseVLAN(s string) int32 {
	first, _, _ := strings.Cut(s, ",")
	n, err := strconv.ParseInt(strings.TrimSpace(first), 10, 32)
	if err != nil || n < 1 || n > 4094 {
		return 0
	}
	return int32(n)
}

// interfaceOSIE returns the instance-wide OSIE settings a v1alpha1 interface
// implies. v1alpha1 configures the OSIE per interface; v1alpha2 per Hardware,
// where the URLs must be absolute.
func interfaceOSIE(iface Interface) v1alpha2.OSIE {
	o := v1alpha2.OSIE{}
	if iface.Isoboot != nil {
		o.ISOURL = httpURL(iface.Isoboot.SourceISO)
	}
	if iface.Netboot == nil || iface.Netboot.OSIE == nil {
		return o
	}
	src := iface.Netboot.OSIE
	o.KernelParams = slices.Clone(src.KernelParams)
	if src.BaseURL != "" {
		o.KernelURL = httpURL(joinURL(src.BaseURL, convert.OrDefault(src.Kernel, defaultKernel)))
		o.InitrdURL = httpURL(joinURL(src.BaseURL, convert.OrDefault(src.Initrd, defaultInitrd)))
	}
	return o
}

// httpURL returns s when it is an absolute http or https URL, which v1alpha2 requires of OSIE URLs,
// and "" otherwise.
func httpURL(s string) string {
	if urlSchemeIn(s, "http", "https") {
		return s
	}
	return ""
}

func urlSchemeIn(s string, schemes ...string) bool {
	u, err := url.Parse(s)
	return err == nil && u.Host != "" && slices.Contains(schemes, u.Scheme)
}

// mergeOSIE fills the unset fields of dst from src; the first interface wins.
func mergeOSIE(dst *v1alpha2.OSIE, src v1alpha2.OSIE) {
	if dst.ISOURL == "" {
		dst.ISOURL = src.ISOURL
	}
	if dst.KernelURL == "" {
		dst.KernelURL = src.KernelURL
	}
	if dst.InitrdURL == "" {
		dst.InitrdURL = src.InitrdURL
	}
	if dst.KernelParams == nil {
		dst.KernelParams = src.KernelParams
	}
}

// hardwareSpecToV1 maps every v1alpha2 field that has a v1alpha1 equivalent.
func hardwareSpecToV1(s v1alpha2.HardwareSpec) HardwareSpec {
	d := HardwareSpec{References: referencesToV1(s.References, "")}
	if s.Agent != nil {
		d.AgentID = s.Agent.ID
	}
	if s.Workflows != nil {
		d.Auto = AutoCapabilities{EnrollmentEnabled: convert.Deref(s.Workflows.EnrollmentEnabled)}
	}
	for _, sd := range s.StorageDevices {
		d.Disks = append(d.Disks, Disk{Device: sd.Name})
	}

	if inst := s.Instance; inst != nil {
		d.UserData = convert.CopyPtr(inst.UserData)
		d.VendorData = convert.CopyPtr(inst.VendorData)
	}
	var osie v1alpha2.OSIE
	if s.OSIE != nil {
		osie = *s.OSIE
	}
	md := HardwareMetadata{}
	if inst := s.Instance; inst != nil && inst.LookupID != "" {
		md.Instance = &MetadataInstance{ID: inst.LookupID}
	}
	for _, f := range osie.Files {
		md.OSIEFiles = append(md.OSIEFiles, OSIEFile{Path: f.Path, Contents: f.Contents, Mode: f.Mode})
	}
	if !reflect.DeepEqual(md, HardwareMetadata{}) {
		d.Metadata = &md
	}
	arch := ""
	if s.Platform != nil {
		arch = s.Platform.Arch
	}
	uefi := platformFirmware(s.Platform) != v1alpha2.FirmwareInterfaceBIOS

	for _, mac := range slices.Sorted(maps.Keys(s.NetworkInterfaces)) {
		d.Interfaces = append(d.Interfaces, interfaceToV1(mac, s.NetworkInterfaces[mac], arch, uefi, osie))
	}
	return d
}

func interfaceToV1(mac v1alpha2.MAC, ni v1alpha2.NetworkInterface, arch string, uefi bool, osie v1alpha2.OSIE) Interface {
	dh := &DHCP{MAC: string(mac), Arch: arch, UEFI: uefi}
	var ip *v1alpha2.IPConfig
	v6 := false
	if ni.IPAM != nil {
		dh.Hostname = convert.Deref(ni.IPAM.Hostname)
		if v := convert.Deref(ni.IPAM.VLANID); v > 0 {
			dh.VLANID = strconv.Itoa(int(v))
		}
		switch {
		case ni.IPAM.IPv4 != nil:
			ip = ni.IPAM.IPv4
		case ni.IPAM.IPv6 != nil:
			ip, v6 = ni.IPAM.IPv6, true
		}
	}
	if ip != nil {
		if len(ip.DomainSearchList) > 0 {
			dh.DomainName = ip.DomainSearchList[0]
		}
		for _, n := range ip.Nameservers {
			dh.NameServers = append(dh.NameServers, string(n))
		}
		for _, n := range ip.NTPServers {
			dh.TimeServers = append(dh.TimeServers, string(n))
		}
		dh.ClasslessStaticRoutes = routesToV1(ip.ClasslessStaticRoutes)
		if ip.Address != "" || ip.Gateway != "" || ip.Prefix != 0 {
			dh.IP = &IP{Address: ip.Address, Gateway: ip.Gateway, Family: 4}
			if v6 {
				dh.IP.Family = 6
			}
			dh.IP.Netmask = prefixToNetmask(ip.Prefix, v6)
		}
	}

	iface := Interface{DHCP: dh}
	if ni.DHCP != nil {
		if v6 && ni.DHCP.IPv6 != nil {
			dh.LeaseTime = convert.Deref(ni.DHCP.IPv6.ValidLifetimeSeconds)
		} else if ni.DHCP.IPv4 != nil {
			dh.LeaseTime = convert.Deref(ni.DHCP.IPv4.LeaseTimeSeconds)
		}
		iface.DisableDHCP = (ni.DHCP.IPv4 != nil && convert.Deref(ni.DHCP.IPv4.Disabled)) || (v6 && ni.DHCP.IPv6 != nil && convert.Deref(ni.DHCP.IPv6.Disabled))
	}

	n := &Netboot{AllowPXE: convert.Ptr(true), AllowWorkflow: convert.Ptr(true)}
	if nb := ni.Netboot; nb != nil {
		n.AllowPXE = convert.Ptr(!convert.Deref(nb.Disabled))
		if nb.IPXE != nil {
			n.IPXE = &IPXE{URL: nb.IPXE.URL, Contents: nb.IPXE.Script, Binary: nb.IPXE.Binary}
		}
		if nb.PXELINUX != nil {
			n.PXELINUX = &PXELINUX{Config: nb.PXELINUX.Config}
		}
		if nb.RPI != nil {
			n.RPI = &RPI{ConfigTxt: nb.RPI.ConfigTxt, FirmwarePath: nb.RPI.FirmwarePath, SerialNum: nb.RPI.SerialNumber}
		}
		if nb.IPv4 != nil {
			dh.TFTPServerName = nb.IPv4.TFTPServerName
			dh.BootFileName = nb.IPv4.BootFileName
		}
	}
	if o := osieToV1(osie); o != nil {
		n.OSIE = o
	}
	iface.Netboot = n
	if osie.ISOURL != "" {
		iface.Isoboot = &Isoboot{SourceISO: osie.ISOURL}
	}
	return iface
}

// osieToV1 splits the v1alpha2 OSIE URLs into the v1alpha1 base URL and file
// names. It is the inverse of interfaceOSIE for the URLs interfaceOSIE builds.
func osieToV1(o v1alpha2.OSIE) *OSIE {
	if o.KernelURL == "" && o.InitrdURL == "" && len(o.KernelParams) == 0 {
		return nil
	}
	out := &OSIE{KernelParams: slices.Clone(o.KernelParams)}
	kBase, kName := splitURL(o.KernelURL)
	iBase, iName := splitURL(o.InitrdURL)
	switch {
	case o.KernelURL == "":
		out.BaseURL = iBase
	case o.InitrdURL == "" || kBase == iBase:
		out.BaseURL = kBase
	default:
		// Different directories cannot be expressed as one base URL; keep the kernel's.
		out.BaseURL = kBase
	}
	if kName != defaultKernel {
		out.Kernel = kName
	}
	if iName != defaultInitrd {
		out.Initrd = iName
	}
	return out
}

// stripHardwareV1 drops the fields that convert without loss and can be large,
// so the annotation stays small. refillHardwareV1 restores them.
func stripHardwareV1(s HardwareSpec) HardwareSpec {
	s = *s.DeepCopy()
	s.UserData, s.VendorData = nil, nil
	if s.Metadata != nil {
		for i := range s.Metadata.OSIEFiles {
			s.Metadata.OSIEFiles[i].Contents = ""
		}
	}
	return s
}

func refillHardwareV1(s *HardwareSpec, from HardwareSpec) {
	s.UserData, s.VendorData = from.UserData, from.VendorData
	if s.Metadata != nil && from.Metadata != nil && len(s.Metadata.OSIEFiles) == len(from.Metadata.OSIEFiles) {
		for i := range s.Metadata.OSIEFiles {
			s.Metadata.OSIEFiles[i].Contents = from.Metadata.OSIEFiles[i].Contents
		}
	}
}

func stripHardwareV2(s v1alpha2.HardwareSpec) v1alpha2.HardwareSpec {
	s = *s.DeepCopy()
	if s.Instance != nil {
		s.Instance.UserData, s.Instance.VendorData = nil, nil
	}
	if s.OSIE != nil {
		for i := range s.OSIE.Files {
			s.OSIE.Files[i].Contents = ""
		}
	}
	return s
}

func refillHardwareV2(s *v1alpha2.HardwareSpec, from v1alpha2.HardwareSpec) {
	if s.Instance != nil && from.Instance != nil {
		s.Instance.UserData, s.Instance.VendorData = from.Instance.UserData, from.Instance.VendorData
	}
	if s.OSIE != nil && from.OSIE != nil && len(s.OSIE.Files) == len(from.OSIE.Files) {
		for i := range s.OSIE.Files {
			s.OSIE.Files[i].Contents = from.OSIE.Files[i].Contents
		}
	}
}

// restoreHardwareV2 copies into s, a v1alpha2 spec mapped from a v1alpha1 object
// that was changed, the v1alpha2 data v1alpha1 cannot represent.
func restoreHardwareV2(s *v1alpha2.HardwareSpec, hub v1alpha2.HardwareSpec) {
	s.BMC = hub.BMC
	s.Vars = hub.Vars
	if hub.Agent != nil && hub.Agent.Authentication != nil {
		if s.Agent == nil {
			s.Agent = &v1alpha2.Agent{}
		}
		s.Agent.Authentication = hub.Agent.Authentication
	}
	if hub.Workflows != nil && hub.Workflows.Disabled != nil {
		if s.Workflows == nil {
			s.Workflows = &v1alpha2.HardwareWorkflows{}
		}
		s.Workflows.Disabled = hub.Workflows.Disabled
	}
	if hub.Platform != nil && hub.Platform.Arch != "" && (s.Platform == nil || s.Platform.Arch == "") {
		if s.Platform == nil {
			s.Platform = &v1alpha2.Platform{}
		}
		s.Platform.Arch = hub.Platform.Arch
	}
	if hub.Instance != nil {
		if s.Instance == nil {
			s.Instance = &v1alpha2.Instance{}
		}
		s.Instance.MetaData = hub.Instance.MetaData
		s.Instance.NetworkConfig = hub.Instance.NetworkConfig
	}
	for mac, ni := range s.NetworkInterfaces {
		old, ok := hub.NetworkInterfaces[mac]
		if !ok {
			continue
		}
		if old.IPAM != nil {
			if ni.IPAM == nil {
				ni.IPAM = &v1alpha2.IPAM{}
			}
			// A v1alpha1 interface carries one address; keep the other family.
			if ni.IPAM.IPv4 != nil && ni.IPAM.IPv6 == nil {
				ni.IPAM.IPv6 = old.IPAM.IPv6
			}
			if ni.IPAM.IPv6 != nil && ni.IPAM.IPv4 == nil {
				ni.IPAM.IPv4 = old.IPAM.IPv4
			}
			restoreSearchList(ni.IPAM.IPv4, old.IPAM.IPv4)
			restoreSearchList(ni.IPAM.IPv6, old.IPAM.IPv6)
		}
		if old.DHCP != nil && old.DHCP.IPv6 != nil {
			if ni.DHCP == nil {
				ni.DHCP = &v1alpha2.DHCP{}
			}
			if ni.DHCP.IPv6 == nil {
				ni.DHCP.IPv6 = old.DHCP.IPv6.DeepCopy()
			} else {
				if ni.DHCP.IPv6.InformationRefreshTimeSeconds == nil {
					ni.DHCP.IPv6.InformationRefreshTimeSeconds = old.DHCP.IPv6.InformationRefreshTimeSeconds
				}
				if ni.DHCP.IPv6.PreferredLifetimeSeconds == nil {
					ni.DHCP.IPv6.PreferredLifetimeSeconds = old.DHCP.IPv6.PreferredLifetimeSeconds
				}
			}
		}
		if old.Netboot != nil && old.Netboot.IPv6 != nil && ni.Netboot != nil && ni.Netboot.IPv6 == nil {
			ni.Netboot.IPv6 = old.Netboot.IPv6
		}
		s.NetworkInterfaces[mac] = ni
	}
}

// restoreSearchList keeps the extra v1alpha2 search domains when v1alpha1 only
// carried the first one, unchanged.
func restoreSearchList(cur, old *v1alpha2.IPConfig) {
	if cur == nil || old == nil || len(old.DomainSearchList) < 2 || len(cur.DomainSearchList) > 1 {
		return
	}
	if len(cur.DomainSearchList) == 1 && cur.DomainSearchList[0] == old.DomainSearchList[0] {
		cur.DomainSearchList = slices.Clone(old.DomainSearchList)
	}
}

// restoreHardwareV1 merges a v1alpha1 spec mapped from a changed v1alpha2 object
// (s) with the v1alpha1 spec it was originally converted from (spoke). Whatever
// still converts to the current v1alpha2 data keeps its original v1alpha1 form.
func restoreHardwareV1(s *HardwareSpec, spoke HardwareSpec, hub v1alpha2.HardwareSpec) {
	s.BMCRef = spoke.BMCRef
	s.TinkVersion = spoke.TinkVersion
	s.Resources = spoke.Resources

	if spoke.Metadata != nil {
		md := spoke.Metadata.DeepCopy()
		cur := s.Metadata
		if cur == nil {
			cur = &HardwareMetadata{}
		}
		md.OSIEFiles = cur.OSIEFiles
		if cur.Instance != nil || md.Instance != nil {
			if md.Instance == nil {
				md.Instance = &MetadataInstance{}
			}
			md.Instance.ID = ""
			if cur.Instance != nil {
				md.Instance.ID = cur.Instance.ID
			}
		}
		s.Metadata = md
	}

	// Instance-wide OSIE, arch and firmware: keep the per-interface originals if they still produce
	// what v1alpha2 holds now.
	origOSIE := v1alpha2.OSIE{}
	origArch := ""
	for _, iface := range spoke.Interfaces {
		if _, _, ok := interfaceToV2(iface); ok {
			mergeOSIE(&origOSIE, interfaceOSIE(iface))
			if origArch == "" {
				origArch = iface.DHCP.Arch
			}
		}
	}
	curOSIE := v1alpha2.OSIE{}
	if hub.OSIE != nil {
		curOSIE = *hub.OSIE.DeepCopy()
		curOSIE.Files = nil
	}
	isoSame := origOSIE.ISOURL == curOSIE.ISOURL
	origOSIE.ISOURL, curOSIE.ISOURL = "", ""
	osieSame := reflect.DeepEqual(normalizeOSIE(origOSIE), normalizeOSIE(curOSIE))
	hubArch := ""
	if hub.Platform != nil {
		hubArch = hub.Platform.Arch
	}
	archSame := normalizeArch(origArch) == hubArch
	uefiSame := true
	if mode, known := v1FirmwareMode(spoke); known {
		uefiSame = mode == platformFirmware(hub.Platform)
	}

	byMAC := map[string]Interface{}
	for _, iface := range s.Interfaces {
		byMAC[iface.DHCP.MAC] = iface
	}
	var out []Interface
	for _, orig := range spoke.Interfaces {
		mac, ni, ok := interfaceToV2(orig)
		if !ok {
			// No (valid) MAC, so v1alpha2 never had it: keep it as it was.
			out = append(out, orig)
			continue
		}
		cur, ok := byMAC[string(mac)]
		if !ok {
			continue // removed in v1alpha2
		}
		delete(byMAC, string(mac))
		if reflect.DeepEqual(ni, hub.NetworkInterfaces[mac]) {
			// Unchanged: the original representation, but follow instance-wide changes.
			kept := *orig.DeepCopy()
			if !uefiSame {
				kept.DHCP.UEFI = cur.DHCP.UEFI
			}
			if !osieSame && kept.Netboot != nil {
				kept.Netboot.OSIE = cur.Netboot.OSIE
			}
			if !isoSame {
				kept.Isoboot = cur.Isoboot
			}
			if !archSame {
				kept.DHCP.Arch = cur.DHCP.Arch
			}
			out = append(out, kept)
			continue
		}
		// Changed: the mapped interface plus the fields v1alpha2 has no place for.
		cur.DHCP.IfaceName = orig.DHCP.IfaceName
		if uefiSame {
			cur.DHCP.UEFI = orig.DHCP.UEFI
		}
		if cur.Netboot != nil && orig.Netboot != nil {
			cur.Netboot.AllowWorkflow = orig.Netboot.AllowWorkflow
		}
		if osieSame && orig.Netboot != nil && cur.Netboot != nil {
			cur.Netboot.OSIE = orig.Netboot.OSIE
		}
		if isoSame {
			cur.Isoboot = orig.Isoboot
		}
		if archSame {
			cur.DHCP.Arch = orig.DHCP.Arch
		}
		out = append(out, cur)
	}
	// Interfaces added in v1alpha2, in MAC order.
	for _, iface := range s.Interfaces {
		if _, ok := byMAC[iface.DHCP.MAC]; ok {
			out = append(out, iface)
		}
	}
	s.Interfaces = out
}

func normalizeOSIE(o v1alpha2.OSIE) v1alpha2.OSIE {
	if len(o.KernelParams) == 0 {
		o.KernelParams = nil
	}
	o.Files = nil
	return o
}

func referencesToV2(in map[string]Reference, namespace string) map[string]v1alpha2.Reference {
	var out map[string]v1alpha2.Reference
	for k, r := range in {
		// v1alpha2 references are in the object's namespace, and their names are identifiers.
		if (r.Namespace != "" && r.Namespace != namespace) || !refKeyRE.MatchString(k) {
			continue
		}
		if out == nil {
			out = map[string]v1alpha2.Reference{}
		}
		out[k] = v1alpha2.Reference{Group: r.Group, Name: r.Name, Resource: r.Resource, Version: r.Version}
	}
	return out
}

func referencesToV1(in map[string]v1alpha2.Reference, namespace string) map[string]Reference {
	if in == nil {
		return nil
	}
	out := make(map[string]Reference, len(in))
	for k, r := range in {
		out[k] = Reference{Group: r.Group, Name: r.Name, Namespace: namespace, Resource: r.Resource, Version: r.Version}
	}
	return out
}

func routesToV1(in []v1alpha2.ClasslessStaticRoute) []ClasslessStaticRoute {
	var out []ClasslessStaticRoute
	for _, r := range in {
		out = append(out, ClasslessStaticRoute{DestinationDescriptor: r.DestinationDescriptor, Router: r.Router})
	}
	return out
}

// isV6 reports whether a v1alpha1 IP is IPv6, by family or by address.
func isV6(ip *IP) bool {
	if ip == nil {
		return false
	}
	if ip.Family == 6 {
		return true
	}
	a, err := netip.ParseAddr(ip.Address)
	return err == nil && a.Is6() && !a.Is4In6()
}

// parsePrefix converts a v1alpha1 netmask to a prefix length: a dotted IPv4 mask, an IPv6 mask, or a
// decimal prefix length (v1alpha1 has no IPv6 netmask, so that is how one is written). A
// non-contiguous or unparsable netmask has no prefix form and yields 0.
func parsePrefix(mask string, v6 bool) int32 {
	if n, err := strconv.ParseInt(strings.TrimPrefix(mask, "/"), 10, 32); err == nil {
		if n >= 1 && ((!v6 && n <= 32) || (v6 && n <= 128)) {
			return int32(n)
		}
		return 0
	}
	ip := net.ParseIP(mask)
	if ip == nil {
		return 0
	}
	if v4 := ip.To4(); v4 != nil && !v6 {
		ones, bits := net.IPMask(v4).Size()
		if bits == 0 {
			return 0
		}
		return int32(min(ones, 32)) //nolint:gosec // bounded by the mask size
	}
	if ip.To4() == nil && v6 {
		ones, bits := net.IPMask(ip.To16()).Size()
		if bits == 0 {
			return 0
		}
		return int32(min(ones, 128)) //nolint:gosec // bounded by the mask size
	}
	return 0
}

func prefixToNetmask(prefix int32, v6 bool) string {
	if prefix < 1 {
		return ""
	}
	if v6 {
		return strconv.Itoa(int(prefix))
	}
	if prefix > 32 {
		return ""
	}
	return net.IP(net.CIDRMask(int(prefix), 32)).String()
}

// joinURL joins a base URL and a file name the way Smee's iPXE script does
// ("${base}/${name}").
func joinURL(base, name string) string {
	if base == "" {
		return name
	}
	return strings.TrimSuffix(base, "/") + "/" + name
}

// splitURL is the inverse of joinURL.
func splitURL(u string) (base, name string) {
	if u == "" {
		return "", ""
	}
	if i := strings.LastIndex(u, "/"); i >= 0 {
		if parsed, err := url.Parse(u); err == nil && parsed.Scheme != "" && i < len(parsed.Scheme)+3 {
			return u, "" // only a host, no path
		}
		return u[:i], u[i+1:]
	}
	return "", u
}

// The firmware (UEFI or BIOS) a Hardware boots with is spec.platform.firmware, UEFI when unset.
// v1alpha1 says it per interface (dhcp.uefi), and a boot device was set to EFI when any interface said
// so, so a v1alpha1 Hardware is UEFI when any of its interfaces sets dhcp.uefi and BIOS when it has
// interfaces and none does.

// applyUEFIToFirmware carries a v1alpha1 change of dhcp.uefi into s, the v1alpha2 spec mapped from v1
// and restored from the previous v1alpha2 spec: when v1's interfaces now say otherwise than
// s.platform.firmware, which they were read with, the v1alpha1 client changed it.
func applyUEFIToFirmware(s *v1alpha2.HardwareSpec, v1 HardwareSpec) {
	want, known := v1FirmwareMode(v1)
	if !known || platformFirmware(s.Platform) == want {
		return
	}
	if want == v1alpha2.FirmwareInterfaceBIOS && s.Platform != nil && !biosAllowed(s.Platform.Arch) {
		return // v1alpha2 rejects BIOS on this arch
	}
	p := &v1alpha2.Platform{}
	if s.Platform != nil {
		p = s.Platform.DeepCopy()
	}
	p.Firmware = ""
	if want == v1alpha2.FirmwareInterfaceBIOS {
		p.Firmware = want
	}
	if *p == (v1alpha2.Platform{}) {
		p = nil
	}
	s.Platform = p
}

// platformFirmware is the firmware mode a spec.platform says, with the default.
func platformFirmware(p *v1alpha2.Platform) v1alpha2.FirmwareInterface {
	if p != nil && p.Firmware == v1alpha2.FirmwareInterfaceBIOS {
		return v1alpha2.FirmwareInterfaceBIOS
	}
	return v1alpha2.FirmwareInterfaceUEFI
}

// v1FirmwareMode is the firmware mode v1alpha1 interfaces say: UEFI when any of them sets dhcp.uefi,
// BIOS when some have DHCP data and none does. It reports false when no interface has DHCP data.
func v1FirmwareMode(s HardwareSpec) (v1alpha2.FirmwareInterface, bool) {
	known := false
	for _, iface := range s.Interfaces {
		if iface.DHCP == nil {
			continue
		}
		known = true
		if iface.DHCP.UEFI {
			return v1alpha2.FirmwareInterfaceUEFI, true
		}
	}
	if !known {
		return "", false
	}
	return v1alpha2.FirmwareInterfaceBIOS, true
}

// HardwareFirmwareMode returns the firmware mode hw boots with: its spec.platform.firmware (UEFI
// when unset). A Hardware created through v1alpha1 that has no spec.platform at all takes the mode
// its v1alpha1 interfaces say, as it did before the conversion wrote spec.platform.firmware.
func HardwareFirmwareMode(hw *v1alpha2.Hardware) v1alpha2.FirmwareInterface {
	if hw.Spec.Platform == nil {
		if mode, ok := V1Alpha1FirmwareMode(hw); ok {
			return mode
		}
	}
	return platformFirmware(hw.Spec.Platform)
}

// V1Alpha1FirmwareMode returns the firmware mode the v1alpha1 interfaces of a
// Hardware created through v1alpha1 say, as they were written through v1alpha1:
// UEFI when any of them sets dhcp.uefi, otherwise BIOS. It reports false for
// Hardware that was not created through v1alpha1, or whose v1alpha1 interfaces
// say nothing.
func V1Alpha1FirmwareMode(hw *v1alpha2.Hardware) (v1alpha2.FirmwareInterface, bool) {
	var spoke convert.Stash[HardwareSpec, hardwareV1Status]
	if found, err := convert.TakeStash(hw, hw.DeepCopy(), convert.AnnotationV1Alpha1, &spoke); err != nil || !found {
		return "", false
	}
	return v1FirmwareMode(spoke.Spec)
}

// BootModeChosen reports whether someone other than the translation of a bmc
// Machine set hw's spec.platform.firmware: a field manager owns it that did not
// write the bmc.AnnotationMachine annotation.
func BootModeChosen(hw *v1alpha2.Hardware) bool {
	translation := map[string]bool{}
	var owners []string
	for _, mf := range hw.ManagedFields {
		if mf.Subresource != "" || mf.FieldsV1 == nil {
			continue
		}
		var fields map[string]any
		if err := json.Unmarshal(mf.FieldsV1.GetRawBytes(), &fields); err != nil {
			continue
		}
		if hasField(fields, "f:metadata", "f:annotations", "f:"+bmc.AnnotationMachine) {
			translation[mf.Manager] = true
		}
		if hasField(fields, "f:spec", "f:platform", "f:firmware") {
			owners = append(owners, mf.Manager)
		}
	}
	for _, owner := range owners {
		if !translation[owner] {
			return true
		}
	}
	return false
}

// TranslatedBootModePending reports whether hw's BMC connection was translated
// from a bmc Machine while its v1alpha1 interfaces say a firmware mode (want)
// that spec.platform.firmware does not, and nobody chose the firmware.
func TranslatedBootModePending(hw *v1alpha2.Hardware) (want v1alpha2.FirmwareInterface, pending bool) {
	if hw.Annotations[bmc.AnnotationMachine] == "" || hw.Spec.BMC == nil || BootModeChosen(hw) {
		return "", false
	}
	want, ok := V1Alpha1FirmwareMode(hw)
	if !ok || platformFirmware(hw.Spec.Platform) == want {
		return "", false
	}
	return want, true
}

// hasField reports whether a managed fields set (fieldsV1) contains path.
func hasField(fields map[string]any, path ...string) bool {
	for _, p := range path {
		next, ok := fields[p].(map[string]any)
		if !ok {
			return false
		}
		fields = next
	}
	return true
}

// HardwareBMCRef returns the v1alpha1 bmcRef of a Hardware converted from
// v1alpha1: the deprecated bmc Machine that holds its BMC connection. v1alpha2
// has no such field; the reference survives in the conversion annotation.
func HardwareBMCRef(hw *v1alpha2.Hardware) *corev1.TypedLocalObjectReference {
	var spoke convert.Stash[HardwareSpec, hardwareV1Status]
	if found, err := convert.TakeStash(hw, hw.DeepCopy(), convert.AnnotationV1Alpha1, &spoke); err != nil || !found {
		return nil
	}
	return spoke.Spec.BMCRef
}
