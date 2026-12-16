package tinkerbell

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/tinkerbell/tinkerbell/api/internal/convert"
	bmcv1 "github.com/tinkerbell/tinkerbell/api/v1alpha1/bmc"

	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	v1alpha2 "github.com/tinkerbell/tinkerbell/api/v1alpha2/tinkerbell"
	"github.com/tinkerbell/tinkerbell/api/v1alpha2/tinkerbell/bmc"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/randfill"
)

// apiRoundTrip mimics the API server: objects travel as JSON.
func apiRoundTrip[T any](t *testing.T, in *T) *T {
	t.Helper()
	b, err := json.Marshal(in)
	if err != nil {
		t.Fatal(err)
	}
	out := new(T)
	if err := json.Unmarshal(b, out); err != nil {
		t.Fatal(err)
	}
	return out
}

var cmpOpts = []cmp.Option{cmpopts.EquateEmpty()}

func v1Hardware() *Hardware {
	return &Hardware{
		TypeMeta:   metav1.TypeMeta{APIVersion: "tinkerbell.org/v1alpha1", Kind: "Hardware"},
		ObjectMeta: metav1.ObjectMeta{Name: "hw1", Namespace: "tink", Labels: map[string]string{"a": "b"}},
		Spec: HardwareSpec{
			AgentID: "52:54:00:00:00:01",
			BMCRef:  &corev1.TypedLocalObjectReference{Kind: "Machine", Name: "bmc-hw1"},
			Interfaces: []Interface{
				{
					// Upper case MAC, explicit allowPXE, OSIE base URL only.
					DHCP: &DHCP{
						MAC: "52:54:00:00:00:01", Hostname: "hw1", DomainName: "example.com", LeaseTime: 3600,
						NameServers: []string{"1.1.1.1"}, TimeServers: []string{"10.0.0.2"}, Arch: "x86_64", UEFI: true,
						IfaceName: "eno1", VLANID: "10",
						IP:                    &IP{Address: "10.0.0.5", Netmask: "255.255.255.0", Gateway: "10.0.0.1", Family: 4},
						ClasslessStaticRoutes: []ClasslessStaticRoute{{DestinationDescriptor: "10.1.0.0/16", Router: "10.0.0.1"}},
					},
					Netboot: &Netboot{
						AllowPXE: convert.Ptr(true), AllowWorkflow: convert.Ptr(true),
						OSIE: &OSIE{BaseURL: "http://osie.example.com/hook", KernelParams: []string{"console=ttyS0"}},
						IPXE: &IPXE{Binary: "ipxe.efi"},
					},
					Isoboot: &Isoboot{SourceISO: "http://iso.example.com/hook.iso"},
				},
				{
					// IPv6, netboot data absent.
					DHCP: &DHCP{
						MAC: "52:54:00:00:00:02", LeaseTime: 7200,
						IP: &IP{Address: "2001:db8::5", Netmask: "64", Gateway: "2001:db8::1", Family: 6},
					},
					DisableDHCP: true,
				},
				{
					// No MAC: v1alpha2 cannot hold it.
					DHCP:    &DHCP{Hostname: "orphan"},
					Netboot: &Netboot{AllowPXE: convert.Ptr(false)},
				},
			},
			References: map[string]Reference{"cfg": {Name: "c", Namespace: "tink", Resource: "configmaps", Version: "v1"}},
			Metadata: &HardwareMetadata{
				State:    "provisioning",
				Facility: &MetadataFacility{FacilityCode: "onprem", PlanSlug: "c3.small"},
				Instance: &MetadataInstance{
					ID: "hw1-id", Hostname: "hw1", SSHKeys: []string{"ssh-ed25519 AAAA"},
					OperatingSystem: &MetadataInstanceOperatingSystem{Slug: "talos"},
				},
				OSIEFiles: []OSIEFile{{Path: "etc/x", Contents: "hello", Mode: "0644"}},
			},
			TinkVersion: 2,
			Disks:       []Disk{{Device: "/dev/nvme0n1"}},
			Resources:   map[string]resource.Quantity{"cpu": resource.MustParse("8")},
			UserData:    convert.Ptr("#cloud-config\n"),
			VendorData:  convert.Ptr("vendor"),
		},
		Status: HardwareStatus{
			State: HardwareReady,
			Attributes: &HardwareAttributes{InBand: &Attributes{
				CollectionMethod: "agent",
				CPU:              &CPU{TotalCores: 8},
				BlockDevices:     []BlockDevice{{Name: "nvme0n1", Path: "pci-0000:01:00.0-nvme-1"}},
			}},
		},
	}
}

func toV2(t *testing.T, in *Hardware) *v1alpha2.Hardware {
	t.Helper()
	out := &v1alpha2.Hardware{}
	if err := apiRoundTrip(t, in).ConvertTo(out); err != nil {
		t.Fatal(err)
	}
	return apiRoundTrip(t, out)
}

func toV1(t *testing.T, in *v1alpha2.Hardware) *Hardware {
	t.Helper()
	out := &Hardware{}
	if err := out.ConvertFrom(apiRoundTrip(t, in)); err != nil {
		t.Fatal(err)
	}
	return apiRoundTrip(t, out)
}

func TestHardwareToV1Alpha2Mapping(t *testing.T) {
	got := toV2(t, v1Hardware())
	s := got.Spec

	if s.Platform == nil || s.Platform.Arch != "x86_64" || s.Platform.Firmware != "" || s.Agent == nil || s.Agent.ID != "52:54:00:00:00:01" {
		t.Errorf("platform/agent: got %+v %+v", s.Platform, s.Agent)
	}
	if len(s.NetworkInterfaces) != 2 {
		t.Fatalf("want 2 interfaces (the MAC-less one has no v1alpha2 form), got %d", len(s.NetworkInterfaces))
	}
	n1 := s.NetworkInterfaces["52:54:00:00:00:01"]
	wantIPv4 := &v1alpha2.IPConfig{
		Address: "10.0.0.5", Gateway: "10.0.0.1", Prefix: 24,
		DomainSearchList: []string{"example.com"}, Nameservers: []v1alpha2.Nameserver{"1.1.1.1"}, NTPServers: []v1alpha2.Timeserver{"10.0.0.2"},
		ClasslessStaticRoutes: []v1alpha2.ClasslessStaticRoute{{DestinationDescriptor: "10.1.0.0/16", Router: "10.0.0.1"}},
	}
	if d := cmp.Diff(wantIPv4, n1.IPAM.IPv4, cmpOpts...); d != "" {
		t.Errorf("ipam.ipv4 (-want +got):\n%s", d)
	}
	if convert.Deref(n1.IPAM.Hostname) != "hw1" || convert.Deref(n1.IPAM.VLANID) != 10 {
		t.Errorf("ipam hostname/vlanID: %+v", n1.IPAM)
	}
	if convert.Deref(n1.Netboot.Disabled) || n1.Netboot.IPXE.Binary != "ipxe.efi" || convert.Deref(n1.DHCP.IPv4.LeaseTimeSeconds) != 3600 {
		t.Errorf("netboot/lease: %+v %+v", n1.Netboot, n1.DHCP.IPv4)
	}
	n2 := s.NetworkInterfaces["52:54:00:00:00:02"]
	if n2.IPAM.IPv6 == nil || n2.IPAM.IPv6.Address != "2001:db8::5" || n2.IPAM.IPv6.Prefix != 64 || n2.IPAM.IPv4 != nil {
		t.Errorf("ipv6 interface: %+v", n2.IPAM)
	}
	if !convert.Deref(n2.DHCP.IPv4.Disabled) || !convert.Deref(n2.DHCP.IPv6.Disabled) || convert.Deref(n2.DHCP.IPv6.ValidLifetimeSeconds) != 7200 {
		t.Errorf("disableDhcp/lease should disable both families: %+v %+v", n2.DHCP.IPv4, n2.DHCP.IPv6)
	}
	if !convert.Deref(n2.Netboot.Disabled) {
		t.Error("an interface without v1alpha1 netboot data must not netboot")
	}

	wantOSIE := &v1alpha2.OSIE{
		ISOURL:       "http://iso.example.com/hook.iso",
		KernelURL:    "http://osie.example.com/hook/vmlinuz-${arch}",
		InitrdURL:    "http://osie.example.com/hook/initramfs-${arch}",
		KernelParams: []string{"console=ttyS0"},
		Files:        []v1alpha2.OSIEFile{{Path: "etc/x", Contents: "hello", Mode: "0644"}},
	}
	if d := cmp.Diff(wantOSIE, s.OSIE, cmpOpts...); d != "" {
		t.Errorf("osie (-want +got):\n%s", d)
	}
	if s.Instance.LookupID != "hw1-id" || convert.Deref(s.Instance.UserData) != "#cloud-config\n" {
		t.Errorf("instance: %+v", s.Instance)
	}
	if len(s.StorageDevices) != 1 || s.StorageDevices[0].Name != "/dev/nvme0n1" {
		t.Errorf("storage devices: %+v", s.StorageDevices)
	}
	if got.Status.Attributes == nil || got.Status.Attributes.InBand.BlockDevices[0].Path != "pci-0000:01:00.0-nvme-1" {
		t.Errorf("status attributes: %+v", got.Status.Attributes)
	}
	if _, ok := got.Annotations[convert.AnnotationV1Alpha1]; !ok {
		t.Error("missing conversion annotation")
	}
}

// What v1alpha1 can say and v1alpha2 cannot hold is left out of the v1alpha2 object, which must still
// be valid, and comes back from the annotation.
func TestHardwareToV1Alpha2LeavesOutWhatV1Alpha2CannotHold(t *testing.T) {
	src := v1Hardware()
	dh := src.Spec.Interfaces[0].DHCP
	dh.TimeServers = []string{"pool.ntp.org", "10.0.0.2"}
	dh.NameServers = []string{"dns.example.com", "2001:db8::53"}
	dh.VLANID = "4095"
	dh.IP.Gateway = "192.168.9.1" // outside 10.0.0.0/24
	dh.Hostname = "not a hostname"
	src.Spec.Interfaces[1].DHCP.IP.Netmask = "" // an address needs a prefix
	src.Spec.Interfaces[0].Netboot.OSIE = &OSIE{Kernel: "relative"}
	src.Spec.Interfaces[0].Isoboot = &Isoboot{SourceISO: "ftp://x/y.iso"}
	src.Spec.References = map[string]Reference{
		"ok": {Name: "c", Resource: "configmaps", Version: "v1"}, "bad-key": {Name: "c", Resource: "configmaps", Version: "v1"},
		"elsewhere": {Name: "c", Namespace: "other", Resource: "configmaps", Version: "v1"},
	}
	src.Spec.Disks = []Disk{{Device: "sda"}, {Device: "/dev/sda"}}

	got := toV2(t, src)
	s := got.Spec
	n1 := s.NetworkInterfaces["52:54:00:00:00:01"]
	if d := cmp.Diff([]v1alpha2.Nameserver{"2001:db8::53"}, n1.IPAM.IPv6.Nameservers); d != "" {
		t.Errorf("an IPv6 nameserver moves to ipv6 (-want +got):\n%s", d)
	}
	if len(n1.IPAM.IPv4.Nameservers) != 0 {
		t.Errorf("ipv4 nameservers: %v", n1.IPAM.IPv4.Nameservers)
	}
	if d := cmp.Diff([]v1alpha2.Timeserver{"10.0.0.2"}, n1.IPAM.IPv4.NTPServers); d != "" {
		t.Errorf("hostnames are not time servers (-want +got):\n%s", d)
	}
	if n1.IPAM.VLANID != nil || n1.IPAM.Hostname != nil || n1.IPAM.IPv4.Gateway != "" {
		t.Errorf("vlan 4095, a bad hostname and a gateway outside the subnet are left out: %+v %+v", n1.IPAM, n1.IPAM.IPv4)
	}
	if n2 := s.NetworkInterfaces["52:54:00:00:00:02"]; n2.IPAM != nil && n2.IPAM.IPv6 != nil && n2.IPAM.IPv6.Address != "" {
		t.Errorf("an address without a prefix is left out: %+v", n2.IPAM.IPv6)
	}
	if s.OSIE.KernelURL != "" || s.OSIE.ISOURL != "" {
		t.Errorf("relative and non-http URLs are left out: %+v", s.OSIE)
	}
	if len(s.References) != 1 || s.References["ok"].Name != "c" {
		t.Errorf("only references in the namespace, with identifier names, remain: %+v", s.References)
	}
	if len(s.StorageDevices) != 1 || s.StorageDevices[0].Name != "/dev/sda" {
		t.Errorf("storage devices: %+v", s.StorageDevices)
	}

	back := toV1(t, got)
	delete(back.Annotations, convert.AnnotationV1Alpha2)
	if d := cmp.Diff(apiRoundTrip(t, src), back, cmpOpts...); d != "" {
		t.Errorf("what v1alpha2 could not hold did not come back (-want +got):\n%s", d)
	}
}

func TestHardwareRoundTripFromV1Alpha1(t *testing.T) {
	orig := v1Hardware()
	hub := toV2(t, orig)
	back := toV1(t, hub)

	if d := cmp.Diff(apiRoundTrip(t, orig), back, cmpOpts...); d != "" {
		// The only difference allowed is the reverse annotation.
		if _, ok := back.Annotations[convert.AnnotationV1Alpha2]; !ok {
			t.Fatal("missing v1alpha2 conversion annotation")
		}
		delete(back.Annotations, convert.AnnotationV1Alpha2)
		if d := cmp.Diff(apiRoundTrip(t, orig), back, cmpOpts...); d != "" {
			t.Errorf("v1alpha1 -> v1alpha2 -> v1alpha1 changed the object (-want +got):\n%s", d)
		}
	}
}

func v2Hardware() *v1alpha2.Hardware {
	return &v1alpha2.Hardware{
		TypeMeta:   metav1.TypeMeta{APIVersion: "tinkerbell.org/v1alpha2", Kind: "Hardware"},
		ObjectMeta: metav1.ObjectMeta{Name: "hw2", Namespace: "tink"},
		Spec: v1alpha2.HardwareSpec{
			Agent:    &v1alpha2.Agent{ID: "52:54:00:00:00:10", Authentication: &v1alpha2.Authentication{TPM: &v1alpha2.TPM{EKPublicKeyHash: strings.Repeat("ab", 32)}}},
			Platform: &v1alpha2.Platform{Arch: "aarch64"},
			BMC: &v1alpha2.HardwareBMC{Connection: bmc.Connection{
				Host:                 "10.0.80.1",
				CredentialsSecretRef: &bmc.CredentialsSecretReference{Name: "creds"},
				ProviderOptions:      &bmc.ProviderOptions{Redfish: &bmc.RedfishOptions{Port: 443}},
			}},
			Instance: &v1alpha2.Instance{LookupID: "abc", MetaData: convert.Ptr("instance-id: abc"), UserData: convert.Ptr("big")},
			Vars:     map[string]string{"k": "v"},
			OSIE:     &v1alpha2.OSIE{KernelURL: "http://osie.example.com/hook/vmlinuz-custom", InitrdURL: "http://osie.example.com/hook/initramfs-custom"},
			NetworkInterfaces: v1alpha2.NetworkInterfaces{
				"52:54:00:00:00:10": {
					IPAM: &v1alpha2.IPAM{
						IPv4: &v1alpha2.IPConfig{Address: "10.0.0.10", Prefix: 24, Gateway: "10.0.0.1", DomainSearchList: []string{"a.example", "b.example"}},
						IPv6: &v1alpha2.IPConfig{Address: "2001:db8::10", Prefix: 64},
					},
					DHCP: &v1alpha2.DHCP{
						IPv4: &v1alpha2.DHCPv4{LeaseTimeSeconds: convert.Ptr[int64](86400)},
						IPv6: &v1alpha2.DHCPv6{PreferredLifetimeSeconds: convert.Ptr[int64](600), ValidLifetimeSeconds: convert.Ptr[int64](1200)},
					},
					Netboot: &v1alpha2.Netboot{IPv6: &v1alpha2.Netbootv6{BootFileURL: "tftp://[2001:db8::1]/x.efi"}},
				},
			},
		},
		Status: v1alpha2.HardwareStatus{Conditions: []metav1.Condition{{
			Type: v1alpha2.HardwareConditionContactable, Status: metav1.ConditionTrue, Reason: v1alpha2.HardwareReasonReachable,
			LastTransitionTime: metav1.Unix(1000, 0),
		}}},
	}
}

func TestHardwareRoundTripFromV1Alpha2(t *testing.T) {
	orig := v2Hardware()
	spoke := toV1(t, orig)
	if len(spoke.Spec.Interfaces) != 1 || spoke.Spec.Interfaces[0].DHCP.IP.Address != "10.0.0.10" || spoke.Spec.Interfaces[0].DHCP.IP.Netmask != "255.255.255.0" {
		t.Errorf("v1alpha1 view: %+v", spoke.Spec.Interfaces)
	}
	if o := spoke.Spec.Interfaces[0].Netboot.OSIE; o == nil || o.Kernel != "vmlinuz-custom" || o.BaseURL != "http://osie.example.com/hook" {
		t.Errorf("kernel URL should map to a base URL and a kernel name: %+v", o)
	}
	back := toV2(t, spoke)
	delete(back.Annotations, convert.AnnotationV1Alpha1)
	if d := cmp.Diff(apiRoundTrip(t, orig), back, cmpOpts...); d != "" {
		t.Errorf("v1alpha2 -> v1alpha1 -> v1alpha2 changed the object (-want +got):\n%s", d)
	}
}

// A v1alpha2 client changes an object that came from v1alpha1: the change shows in
// v1alpha1 and everything v1alpha2 cannot express is still there.
func TestHardwareRestoreAfterV1Alpha2Change(t *testing.T) {
	hub := toV2(t, v1Hardware())
	ni := hub.Spec.NetworkInterfaces["52:54:00:00:00:01"]
	ni.IPAM.IPv4.Address = "10.0.0.99"
	hub.Spec.NetworkInterfaces["52:54:00:00:00:01"] = ni
	hub.Spec.OSIE.KernelParams = []string{"console=tty0"}

	got := toV1(t, hub)
	s := got.Spec
	if len(s.Interfaces) != 3 {
		t.Fatalf("want 3 interfaces, got %d", len(s.Interfaces))
	}
	if s.Interfaces[0].DHCP.MAC != "52:54:00:00:00:01" || s.Interfaces[2].DHCP.Hostname != "orphan" {
		t.Errorf("interface order not kept: %+v", s.Interfaces)
	}
	i0 := s.Interfaces[0]
	if i0.DHCP.IP.Address != "10.0.0.99" || i0.DHCP.IfaceName != "eno1" || !i0.DHCP.UEFI {
		t.Errorf("changed interface: %+v", i0.DHCP)
	}
	if i0.Netboot.OSIE.KernelParams[0] != "console=tty0" || i0.Netboot.OSIE.BaseURL != "http://osie.example.com/hook" {
		t.Errorf("osie: %+v", i0.Netboot.OSIE)
	}
	// The untouched IPv6 interface converts back exactly.
	if d := cmp.Diff(v1Hardware().Spec.Interfaces[1], s.Interfaces[1], cmpOpts...); d != "" {
		t.Errorf("unchanged interface (-want +got):\n%s", d)
	}
	if s.BMCRef == nil || s.Metadata.Facility.FacilityCode != "onprem" || s.Metadata.Instance.OperatingSystem.Slug != "talos" || s.TinkVersion != 2 {
		t.Errorf("v1alpha1-only data lost: %+v %+v", s.BMCRef, s.Metadata)
	}
	if convert.Deref(s.UserData) != "#cloud-config\n" || s.Metadata.OSIEFiles[0].Contents != "hello" || got.Status.State != HardwareReady {
		t.Error("lossless fields lost")
	}
}

// A v1alpha1 client changes an object that came from v1alpha2.
func TestHardwareRestoreAfterV1Alpha1Change(t *testing.T) {
	spoke := toV1(t, v2Hardware())
	spoke.Spec.Interfaces[0].DHCP.Hostname = "renamed"
	spoke.Labels = map[string]string{"x": "y"}

	got := toV2(t, spoke)
	s := got.Spec
	n := s.NetworkInterfaces["52:54:00:00:00:10"]
	if convert.Deref(n.IPAM.Hostname) != "renamed" {
		t.Errorf("change lost: %+v", n.IPAM)
	}
	if n.IPAM.IPv6 == nil || n.IPAM.IPv6.Address != "2001:db8::10" || len(n.IPAM.IPv4.DomainSearchList) != 2 {
		t.Errorf("v1alpha2-only IPAM lost: %+v", n.IPAM)
	}
	if n.DHCP.IPv6 == nil || convert.Deref(n.DHCP.IPv6.PreferredLifetimeSeconds) != 600 || n.Netboot.IPv6 == nil {
		t.Errorf("v1alpha2-only DHCPv6/netboot lost: %+v %+v", n.DHCP.IPv6, n.Netboot)
	}
	if s.BMC == nil || s.BMC.ProviderOptions.Redfish.Port != 443 || convert.Deref(s.Instance.MetaData) != "instance-id: abc" || s.Vars["k"] != "v" || s.Agent.Authentication == nil {
		t.Errorf("v1alpha2-only spec lost: %+v %+v %+v", s.BMC, s.Instance, s.Agent)
	}
	if len(got.Status.Conditions) != 1 {
		t.Errorf("conditions lost: %+v", got.Status.Conditions)
	}
}

// Arbitrary v1alpha1 specs survive v1alpha1 -> v1alpha2 ->
func TestHardwareRoundTripFuzz(t *testing.T) {
	f := randfill.New().NilChance(0.3).NumElements(0, 3).Funcs(
		func(q *resource.Quantity, _ randfill.Continue) { *q = resource.MustParse("1") },
		func(tm *metav1.Time, c randfill.Continue) { *tm = metav1.Unix(c.Int63n(1<<31), 0) },
	)
	for range 300 {
		in := &Hardware{TypeMeta: metav1.TypeMeta{APIVersion: "tinkerbell.org/v1alpha1", Kind: "Hardware"}, ObjectMeta: metav1.ObjectMeta{Name: "x"}}
		f.Fill(&in.Spec)
		f.Fill(&in.Status.State)
		in = apiRoundTrip(t, in)
		hub := toV2(t, in)
		back := toV1(t, hub)
		delete(back.Annotations, convert.AnnotationV1Alpha2)
		if d := cmp.Diff(in, back, cmpOpts...); d != "" {
			t.Fatalf("round trip changed the object (-want +got):\n%s", d)
		}
	}
}

func TestHardwareBMCRef(t *testing.T) {
	hub := toV2(t, v1Hardware())
	if ref := HardwareBMCRef(hub); ref == nil || ref.Name != "bmc-hw1" {
		t.Errorf("bmcRef: %+v", ref)
	}
	if ref := HardwareBMCRef(v2Hardware()); ref != nil {
		t.Errorf("native v1alpha2 Hardware has no bmcRef, got %+v", ref)
	}
}

// v1HardwareNoUEFI is Hardware created through v1alpha1 whose interface does not
// set dhcp.uefi, as v1alpha1 clients that never knew about it create it.
func v1HardwareNoUEFI() *Hardware {
	return &Hardware{
		ObjectMeta: metav1.ObjectMeta{Name: "talos-9c-6b-00-70-59-8a", Namespace: "tinkerbell"},
		Spec: HardwareSpec{Interfaces: []Interface{{
			DHCP: &DHCP{MAC: "9c:6b:00:70:59:8a", Hostname: "talos-9c-6b-00-70-59-8a", Arch: "x86_64"},
		}}},
	}
}

// Hardware created through v1alpha1 without dhcp.uefi boots with BIOS, which v1alpha2 says in
// spec.platform.firmware; adding spec.bmc does not change it, and a v1alpha2 client that sets the
// firmware changes what v1alpha1 clients see in dhcp.uefi.
func TestHardwareBootModeAfterV1Alpha2AddsBMC(t *testing.T) {
	hub := toV2(t, v1HardwareNoUEFI())
	if hub.Spec.Platform == nil || hub.Spec.Platform.Firmware != v1alpha2.FirmwareInterfaceBIOS {
		t.Fatalf("platform = %+v, want firmware BIOS as v1alpha1 said", hub.Spec.Platform)
	}
	hub.Spec.BMC = &v1alpha2.HardwareBMC{Connection: bmc.Connection{Host: "10.0.80.1"}}
	if got := HardwareFirmwareMode(hub); got != v1alpha2.FirmwareInterfaceBIOS {
		t.Errorf("HardwareFirmwareMode() after adding spec.bmc = %s, want BIOS", got)
	}
	if got := toV1(t, hub); got.Spec.Interfaces[0].DHCP.UEFI {
		t.Errorf("v1alpha1 dhcp.uefi = true, want false")
	}
	if m, ok := V1Alpha1FirmwareMode(hub); !ok || m != v1alpha2.FirmwareInterfaceBIOS {
		t.Errorf("V1Alpha1FirmwareMode() = %s, %v; want BIOS, true: what v1alpha1 wrote", m, ok)
	}

	// Without a spec.platform at all, the Hardware takes the mode its v1alpha1 interfaces say.
	hub.Spec.Platform = nil
	if got := HardwareFirmwareMode(hub); got != v1alpha2.FirmwareInterfaceBIOS {
		t.Errorf("HardwareFirmwareMode() without spec.platform = %s, want BIOS from dhcp.uefi", got)
	}

	hub = toV2(t, v1HardwareNoUEFI())
	hub.Spec.Platform.Firmware = v1alpha2.FirmwareInterfaceUEFI
	if got := HardwareFirmwareMode(hub); got != v1alpha2.FirmwareInterfaceUEFI {
		t.Errorf("HardwareFirmwareMode() = %s, want UEFI", got)
	}
	if got := toV1(t, hub); !got.Spec.Interfaces[0].DHCP.UEFI {
		t.Errorf("v1alpha1 dhcp.uefi = false, want true from spec.platform.firmware")
	}
}

// spec.platform.firmware: BIOS wins over a dhcp.uefi the v1alpha1 data still has.
func TestHardwareBootModeBIOSWinsOverV1Alpha1(t *testing.T) {
	hub := toV2(t, v1Hardware()) // its first interface sets dhcp.uefi
	hub.Spec.Platform.Firmware = v1alpha2.FirmwareInterfaceBIOS

	if got := HardwareFirmwareMode(hub); got != v1alpha2.FirmwareInterfaceBIOS {
		t.Errorf("HardwareFirmwareMode() = %s, want BIOS", got)
	}
	for _, iface := range toV1(t, hub).Spec.Interfaces {
		if iface.DHCP != nil && iface.DHCP.MAC != "" && iface.DHCP.UEFI {
			t.Errorf("interface %s: dhcp.uefi = true, want false from spec.platform.firmware", iface.DHCP.MAC)
		}
	}
}

// Without spec.platform, v1alpha1's dhcp.uefi is the only place that says it, and a v1alpha2 Hardware
// is UEFI, the default.
func TestHardwareBootModeWithoutBMC(t *testing.T) {
	hub := toV2(t, v1Hardware())
	hub.Spec.Platform = nil
	if got := HardwareFirmwareMode(hub); got != v1alpha2.FirmwareInterfaceUEFI {
		t.Errorf("HardwareFirmwareMode() = %s, want UEFI from dhcp.uefi", got)
	}
	if got := HardwareFirmwareMode(&v1alpha2.Hardware{}); got != v1alpha2.FirmwareInterfaceUEFI {
		t.Errorf("HardwareFirmwareMode() of v1alpha2 Hardware without spec.platform = %s, want the default, UEFI", got)
	}
	if _, ok := V1Alpha1FirmwareMode(&v1alpha2.Hardware{}); ok {
		t.Error("V1Alpha1FirmwareMode() of v1alpha2 Hardware reported v1alpha1 data")
	}
}

// A v1alpha1 client that changes dhcp.uefi changes spec.platform.firmware; one that changes something
// else leaves it.
func TestHardwareBootModeFromV1Alpha1Change(t *testing.T) {
	hub := toV2(t, v1HardwareNoUEFI())
	hub.Spec.Platform.Firmware = v1alpha2.FirmwareInterfaceUEFI
	hub.Spec.BMC = &v1alpha2.HardwareBMC{Connection: bmc.Connection{Host: "10.0.80.1"}}

	spoke := toV1(t, hub)
	spoke.Spec.Interfaces[0].DHCP.Hostname = "renamed"
	if got := toV2(t, spoke); HardwareFirmwareMode(got) != v1alpha2.FirmwareInterfaceUEFI {
		t.Errorf("firmware after a v1alpha1 change of something else = %s, want UEFI", HardwareFirmwareMode(got))
	}

	spoke = toV1(t, hub)
	spoke.Spec.Interfaces[0].DHCP.UEFI = false
	got := toV2(t, spoke)
	if HardwareFirmwareMode(got) != v1alpha2.FirmwareInterfaceBIOS || got.Spec.BMC == nil || got.Spec.Platform.Arch != "x86_64" {
		t.Errorf("spec after v1alpha1 turned dhcp.uefi off = %+v %+v, want BIOS with the BMC and arch kept", got.Spec.Platform, got.Spec.BMC)
	}
	if hub.Spec.Platform.Firmware != v1alpha2.FirmwareInterfaceUEFI {
		t.Error("the conversion changed the stashed v1alpha2 spec it read")
	}
}

func TestBootModeChosen(t *testing.T) {
	const (
		translation = `{"f:metadata":{"f:annotations":{"f:bmc.tinkerbell.org/machine":{}}},"f:spec":{"f:bmc":{"f:host":{}},"f:platform":{"f:firmware":{}}}}`
		bootMode    = `{"f:spec":{"f:platform":{"f:firmware":{}}}}`
	)
	entry := func(manager, subresource, fields string) metav1.ManagedFieldsEntry {
		return metav1.ManagedFieldsEntry{Manager: manager, FieldsType: "FieldsV1", Subresource: subresource, FieldsV1: &metav1.FieldsV1{Raw: []byte(fields)}}
	}
	tests := map[string]struct {
		fields []metav1.ManagedFieldsEntry
		want   bool
	}{
		"nobody owns it":                      {},
		"the translation added it":            {fields: []metav1.ManagedFieldsEntry{entry("tinkerbell", "", translation)}},
		"a client applied it":                 {fields: []metav1.ManagedFieldsEntry{entry("tinkerbell", "", translation), entry("terraform", "", bootMode)}, want: true},
		"a client owns it, nobody translated": {fields: []metav1.ManagedFieldsEntry{entry("kubectl-edit", "", bootMode)}, want: true},
		"owned through a subresource only":    {fields: []metav1.ManagedFieldsEntry{entry("terraform", "status", bootMode)}},
		"another manager owns something else": {fields: []metav1.ManagedFieldsEntry{entry("tinkerbell", "", translation), entry("capt", "", `{"f:metadata":{}}`)}},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			hw := &v1alpha2.Hardware{ObjectMeta: metav1.ObjectMeta{ManagedFields: tt.fields}}
			if got := BootModeChosen(hw); got != tt.want {
				t.Errorf("BootModeChosen() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestTranslatedBootModePending(t *testing.T) {
	translated := func(mode v1alpha2.FirmwareInterface) *v1alpha2.Hardware {
		hw := toV2(t, v1HardwareNoUEFI())
		hw.Annotations[bmcv1.AnnotationMachine] = "tinkerbell/m1"
		hw.Spec.BMC = &v1alpha2.HardwareBMC{Connection: bmc.Connection{Host: "10.0.80.1"}}
		hw.Spec.Platform.Firmware = mode
		return hw
	}
	if want, pending := TranslatedBootModePending(translated(v1alpha2.FirmwareInterfaceUEFI)); !pending || want != v1alpha2.FirmwareInterfaceBIOS {
		t.Errorf("translated with the default: TranslatedBootModePending() = %s, %v; want BIOS, true", want, pending)
	}
	if _, pending := TranslatedBootModePending(translated(v1alpha2.FirmwareInterfaceBIOS)); pending {
		t.Error("translated with the firmware dhcp.uefi says: pending")
	}
	chosen := translated(v1alpha2.FirmwareInterfaceUEFI)
	chosen.ManagedFields = []metav1.ManagedFieldsEntry{{Manager: "terraform", FieldsType: "FieldsV1", FieldsV1: &metav1.FieldsV1{Raw: []byte(`{"f:spec":{"f:platform":{"f:firmware":{}}}}`)}}}
	if _, pending := TranslatedBootModePending(chosen); pending {
		t.Error("a firmware a client chose: pending")
	}
	notTranslated := translated(v1alpha2.FirmwareInterfaceUEFI)
	delete(notTranslated.Annotations, bmcv1.AnnotationMachine)
	if _, pending := TranslatedBootModePending(notTranslated); pending {
		t.Error("spec.bmc a v1alpha2 client set: pending")
	}
}
