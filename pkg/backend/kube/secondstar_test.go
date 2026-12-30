package kube

import (
	"context"
	"testing"

	"github.com/google/go-cmp/cmp"
	"github.com/tinkerbell/tinkerbell/api/v1alpha1/bmc"
	v1alpha1 "github.com/tinkerbell/tinkerbell/api/v1alpha1/tinkerbell"
	v1alpha2 "github.com/tinkerbell/tinkerbell/api/v1alpha2/tinkerbell"
	bmcv1alpha2 "github.com/tinkerbell/tinkerbell/api/v1alpha2/tinkerbell/bmc"
	"github.com/tinkerbell/tinkerbell/pkg/data"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

func bmcCredentials(name string) *corev1.Secret {
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "tink"},
		Data:       map[string][]byte{"username": []byte(name + "-user"), "password": []byte(name + "-pass")},
	}
}

func bmcMachineV1Alpha1(name string, opts *bmc.ProviderOptions) *bmc.Machine {
	return &bmc.Machine{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "tink"},
		Spec: bmc.MachineSpec{Connection: bmc.Connection{
			Host:            "10.0.0.10",
			Port:            443,
			AuthSecretRef:   corev1.SecretReference{Name: "machine-creds", Namespace: "tink"},
			ProviderOptions: opts,
		}},
	}
}

func machineIn(namespace string, m *bmc.Machine) *bmc.Machine {
	m.Namespace = namespace
	return m
}

// hardwareWithBMCRef is a v1alpha1 Hardware whose BMC is the bmc Machine named machine.
func hardwareWithBMCRef(machine string, sshKeys ...string) *v1alpha1.Hardware {
	hw := &v1alpha1.Hardware{
		ObjectMeta: metav1.ObjectMeta{Name: "sol1", Namespace: "tink"},
		Spec: v1alpha1.HardwareSpec{
			Interfaces: []v1alpha1.Interface{{DHCP: &v1alpha1.DHCP{MAC: "3c:ec:ef:4c:4f:54"}}},
		},
	}
	if machine != "" {
		hw.Spec.BMCRef = &corev1.TypedLocalObjectReference{APIGroup: ptr("bmc.tinkerbell.org"), Kind: "Machine", Name: machine}
	}
	if len(sshKeys) > 0 {
		hw.Spec.Metadata = &v1alpha1.HardwareMetadata{Instance: &v1alpha1.MetadataInstance{SSHKeys: sshKeys}}
	}
	return hw
}

// TestFilterBMCMachineFromMachine reads the BMC of Hardware created
// through v1alpha1 as SecondStar read it from v1alpha1: from the bmc Machine its
// v1alpha1 bmcRef names, in the Hardware's namespace, with the IPMI port and
// cipher suite of the Machine's IPMI provider options.
func TestFilterBMCMachineFromMachine(t *testing.T) {
	key1, key2 := "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIAa1 a@example.org", "ssh-rsa AAAAB3 b@example.org"
	machineBMC := func(port int, cipherSuite string, sshKeys ...string) *data.BMCMachine {
		return &data.BMCMachine{
			Host: "10.0.0.10", Port: port, CipherSuite: cipherSuite, User: "machine-creds-user", Pass: "machine-creds-pass",
			SSHPublicKeys: sshKeys,
		}
	}
	tests := map[string]struct {
		hw      *v1alpha1.Hardware
		objs    []client.Object
		want    *data.BMCMachine
		wantErr bool
	}{
		"IPMI options": {
			hw:   hardwareWithBMCRef("bmc1", key1),
			objs: []client.Object{bmcMachineV1Alpha1("bmc1", &bmc.ProviderOptions{IPMITOOL: &bmc.IPMITOOLOptions{Port: 6230, CipherSuite: "3"}})},
			want: machineBMC(6230, "3", key1),
		},
		"IPMI defaults": {
			hw: hardwareWithBMCRef("bmc1", key1, key2),
			objs: []client.Object{func() *bmc.Machine {
				m := bmcMachineV1Alpha1("bmc1", &bmc.ProviderOptions{IPMITOOL: &bmc.IPMITOOLOptions{}})
				m.Spec.Connection.Port = 0
				return m
			}()},
			want: machineBMC(623, "17", key1, key2),
		},
		// The connection's top-level port was never read and is not translated:
		// the IPMI port comes only from the IPMI provider options.
		"top-level port of an IPMI only Machine": {
			hw:   hardwareWithBMCRef("bmc1", key1),
			objs: []client.Object{bmcMachineV1Alpha1("bmc1", &bmc.ProviderOptions{IPMITOOL: &bmc.IPMITOOLOptions{}})},
			want: machineBMC(623, "17", key1),
		},
		"no provider options": {
			hw:   hardwareWithBMCRef("bmc1"),
			objs: []client.Object{bmcMachineV1Alpha1("bmc1", nil)},
			want: machineBMC(0, ""),
		},
		"other providers' options": {
			hw: hardwareWithBMCRef("bmc1", key1),
			objs: []client.Object{bmcMachineV1Alpha1("bmc1", &bmc.ProviderOptions{
				Redfish:        &bmc.RedfishOptions{Port: 8443},
				PreferredOrder: []bmc.ProviderName{"gofish"},
			})},
			want: machineBMC(0, "", key1),
		},
		"Secret reference without a namespace": {
			// A Secret reference without a namespace refers to a Secret in the
			// Machine's namespace.
			hw: hardwareWithBMCRef("bmc1", key1),
			objs: []client.Object{func() *bmc.Machine {
				m := bmcMachineV1Alpha1("bmc1", nil)
				m.Spec.Connection.AuthSecretRef.Namespace = ""
				return m
			}()},
			want: machineBMC(0, "", key1),
		},
		"no bmcRef": {
			hw:      hardwareWithBMCRef(""),
			objs:    []client.Object{bmcMachineV1Alpha1("bmc1", nil)},
			wantErr: true,
		},
		"Machine not found": {
			hw:      hardwareWithBMCRef("bmc1"),
			objs:    []client.Object{bmcMachineV1Alpha1("bmc2", nil)},
			wantErr: true,
		},
		"Machine in another namespace": {
			hw:      hardwareWithBMCRef("bmc1"),
			objs:    []client.Object{machineIn("other", bmcMachineV1Alpha1("bmc1", nil))},
			wantErr: true,
		},
		"same Machine name in another namespace": {
			hw: hardwareWithBMCRef("bmc1"),
			objs: []client.Object{
				bmcMachineV1Alpha1("bmc1", nil),
				machineIn("other", bmcMachineV1Alpha1("bmc1", &bmc.ProviderOptions{IPMITOOL: &bmc.IPMITOOLOptions{Port: 1}})),
			},
			want: machineBMC(0, ""),
		},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			objs := append([]client.Object{createdAsV1Alpha1(t, tt.hw), bmcCredentials("machine-creds")}, tt.objs...)
			b := newFakeBackend(t, Backend{}, objs...)

			got, err := b.FilterBMCMachine(context.Background(), data.HardwareFilter{ByName: tt.hw.Name})
			if (err != nil) != tt.wantErr {
				t.Fatalf("err = %v, wantErr %v", err, tt.wantErr)
			}
			if diff := cmp.Diff(tt.want, got); diff != "" {
				t.Fatalf("(-want +got):\n%s", diff)
			}
		})
	}
}

func hardwareWithBMCConnection(conn *bmcv1alpha2.Connection, sshKeys ...string) *v1alpha2.Hardware {
	hw := &v1alpha2.Hardware{ObjectMeta: metav1.ObjectMeta{Name: "sol2", Namespace: "tink"}}
	if conn != nil {
		hw.Spec.BMC = &v1alpha2.HardwareBMC{Connection: *conn}
		if len(sshKeys) > 0 {
			hw.Spec.BMC.SerialConsole = &v1alpha2.SerialConsole{AuthorizedKeys: sshKeys}
		}
	}
	return hw
}

func TestFilterBMCMachine(t *testing.T) {
	credentials := &bmcv1alpha2.CredentialsSecretReference{Name: "hw-creds"}
	createdThroughV1Alpha1 := func(conn *bmcv1alpha2.Connection) *v1alpha2.Hardware {
		hw := createdAsV1Alpha1(t, hardwareWithBMCRef("bmc1", "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIAa1 a@example.org"))
		if conn != nil {
			hw.Spec.BMC = &v1alpha2.HardwareBMC{Connection: *conn}
		}
		return hw
	}
	tests := map[string]struct {
		hw      *v1alpha2.Hardware
		want    *data.BMCMachine
		wantErr bool
	}{
		"connection with IPMI options": {
			hw: hardwareWithBMCConnection(&bmcv1alpha2.Connection{
				Host:                 "10.0.0.20",
				CredentialsSecretRef: credentials,
				ProviderOptions:      &bmcv1alpha2.ProviderOptions{IPMITool: &bmcv1alpha2.IPMITOOLOptions{Port: 6230, CipherSuite: "3"}},
			}, "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIAa1 a@example.org"),
			want: &data.BMCMachine{
				Host: "10.0.0.20", Port: 6230, CipherSuite: "3", User: "hw-creds-user", Pass: "hw-creds-pass",
				SSHPublicKeys: []string{"ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIAa1 a@example.org"},
			},
		},
		"connection with IPMI defaults": {
			hw: hardwareWithBMCConnection(&bmcv1alpha2.Connection{
				Host:                 "10.0.0.20",
				CredentialsSecretRef: credentials,
				ProviderOptions:      &bmcv1alpha2.ProviderOptions{IPMITool: &bmcv1alpha2.IPMITOOLOptions{}},
			}),
			want: &data.BMCMachine{Host: "10.0.0.20", Port: 623, CipherSuite: "17", User: "hw-creds-user", Pass: "hw-creds-pass"},
		},
		// SecondStar defaults the port when the IPMI options do not set one.
		"connection without IPMI options": {
			hw:   hardwareWithBMCConnection(&bmcv1alpha2.Connection{Host: "10.0.0.20", CredentialsSecretRef: credentials}),
			want: &data.BMCMachine{Host: "10.0.0.20", User: "hw-creds-user", Pass: "hw-creds-pass"},
		},
		"credentials keys": {
			hw: hardwareWithBMCConnection(&bmcv1alpha2.Connection{
				Host:                 "10.0.0.20",
				CredentialsSecretRef: &bmcv1alpha2.CredentialsSecretReference{Name: "keyed-creds", UsernameKey: "login", PasswordKey: "secret"},
			}),
			want: &data.BMCMachine{Host: "10.0.0.20", User: "keyed-user", Pass: "keyed-pass"},
		},
		"connection wins over bmcRef": {
			hw: createdThroughV1Alpha1(&bmcv1alpha2.Connection{Host: "10.0.0.20", CredentialsSecretRef: credentials}),
			want: &data.BMCMachine{
				Host: "10.0.0.20", User: "hw-creds-user", Pass: "hw-creds-pass",
				SSHPublicKeys: []string{"ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIAa1 a@example.org"},
			},
		},
		"bmcRef without connection": {
			hw: createdThroughV1Alpha1(nil),
			want: &data.BMCMachine{
				Host: "10.0.0.10", Port: 6230, CipherSuite: "17", User: "machine-creds-user", Pass: "machine-creds-pass",
				SSHPublicKeys: []string{"ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIAa1 a@example.org"},
			},
		},
		"no connection and no bmcRef": {
			hw:      &v1alpha2.Hardware{ObjectMeta: metav1.ObjectMeta{Name: "sol3", Namespace: "tink"}},
			wantErr: true,
		},
		"connection without credentials": {
			hw:      hardwareWithBMCConnection(&bmcv1alpha2.Connection{Host: "10.0.0.20"}),
			wantErr: true,
		},
		"credentials not found": {
			hw: hardwareWithBMCConnection(&bmcv1alpha2.Connection{
				Host:                 "10.0.0.20",
				CredentialsSecretRef: &bmcv1alpha2.CredentialsSecretReference{Name: "missing"},
			}),
			wantErr: true,
		},
		"credentials keys missing": {
			hw: hardwareWithBMCConnection(&bmcv1alpha2.Connection{
				Host:                 "10.0.0.20",
				CredentialsSecretRef: &bmcv1alpha2.CredentialsSecretReference{Name: "hw-creds", UsernameKey: "login"},
			}),
			wantErr: true,
		},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			keyed := bmcCredentials("keyed")
			keyed.Data = map[string][]byte{"login": []byte("keyed-user"), "secret": []byte("keyed-pass")}
			keyed.Name = "keyed-creds"
			b := newFakeBackend(t, Backend{},
				tt.hw,
				bmcCredentials("hw-creds"),
				bmcCredentials("machine-creds"),
				keyed,
				bmcMachineV1Alpha1("bmc1", &bmc.ProviderOptions{IPMITOOL: &bmc.IPMITOOLOptions{Port: 6230}}),
			)
			got, err := b.FilterBMCMachine(context.Background(), data.HardwareFilter{ByName: tt.hw.Name})
			if (err != nil) != tt.wantErr {
				t.Fatalf("err = %v, wantErr %v", err, tt.wantErr)
			}
			if diff := cmp.Diff(tt.want, got); diff != "" {
				t.Fatalf("(-want +got):\n%s", diff)
			}
		})
	}
}

// TestFilterBMCMachineRendered reads the BMC of rendered Hardware: a
// templated bmcRef of Hardware created through v1alpha1 names the Machine its
// rendering names, and the SSH keys are the rendered ones.
func TestFilterBMCMachineRendered(t *testing.T) {
	ctx := context.Background()
	hw := templatedV1Alpha1()
	hw.Spec.UserData = nil
	hw.Spec.BMCRef = &corev1.TypedLocalObjectReference{Kind: "Machine", Name: "{{ .references.net.data.machine }}"}
	hw.Spec.Metadata = &v1alpha1.HardwareMetadata{Instance: &v1alpha1.MetadataInstance{SSHKeys: []string{"{{ .references.net.data.key }}"}}}
	stored := createdAsV1Alpha1(t, hw)
	machine := &bmc.Machine{ObjectMeta: metav1.ObjectMeta{Name: "m", Namespace: "tink"}, Spec: bmc.MachineSpec{Connection: bmc.Connection{
		Host: "host", AuthSecretRef: corev1.SecretReference{Name: "credentials", Namespace: "tink"},
	}}}
	b := newFakeBackend(t, Backend{}, stored, machine, bmcCredentials("credentials"))
	hws := &fakeHardware{}
	b.store = newTestStore(hws, &fakeResolver{refs: map[string]any{"net": map[string]any{"data": map[string]any{"machine": "m", "key": "k"}}}}, &fakeInformers{})
	defer b.store.queue.ShutDown()
	hws.set(stored)
	b.store.render(ctx, client.ObjectKeyFromObject(hw))

	got, err := b.FilterBMCMachine(ctx, data.HardwareFilter{ByName: hw.Name, InNamespace: hw.Namespace})
	if err != nil {
		t.Fatal(err)
	}
	if got.Host != "host" || len(got.SSHPublicKeys) != 1 || got.SSHPublicKeys[0] != "k" {
		t.Fatalf("FilterBMCMachine = %+v, want the rendered Machine name and SSH key", got)
	}
}

// TestFilterBMCMachineLookup keeps the SSH user to Hardware lookup:
// the user names the Hardware, in any namespace, and must name exactly one.
func TestFilterBMCMachineLookup(t *testing.T) {
	conn := &bmcv1alpha2.Connection{Host: "10.0.0.20", CredentialsSecretRef: &bmcv1alpha2.CredentialsSecretReference{Name: "hw-creds"}}
	other := hardwareWithBMCConnection(conn)
	other.Namespace = "other"
	otherCredentials := bmcCredentials("hw-creds")
	otherCredentials.Namespace = "other"
	b := newFakeBackend(t, Backend{}, hardwareWithBMCConnection(conn), other, bmcCredentials("hw-creds"), otherCredentials,
		&v1alpha2.Hardware{ObjectMeta: metav1.ObjectMeta{Name: "single", Namespace: "other"}, Spec: v1alpha2.HardwareSpec{BMC: &v1alpha2.HardwareBMC{Connection: *conn}}})

	if got, err := b.FilterBMCMachine(context.Background(), data.HardwareFilter{ByName: "single"}); err != nil || got.Host != conn.Host {
		t.Fatalf("got %v, %v; want the BMC of the Hardware named single", got, err)
	}
	if _, err := b.FilterBMCMachine(context.Background(), data.HardwareFilter{ByName: "sol2"}); err == nil {
		t.Fatal("a name shared by Hardware in two namespaces must not resolve")
	}
	if _, err := b.FilterBMCMachine(context.Background(), data.HardwareFilter{ByName: "missing"}); err == nil {
		t.Fatal("an unknown name must not resolve")
	}
}

// TestSecondstarKeysFallback: the serial console keys of the BMC win, and the
// v1alpha1 instance SSH keys of Hardware created through v1alpha1 are used when
// the serial console has none.
func TestSecondstarKeysFallback(t *testing.T) {
	console, ssh := "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIAc1 console@example.org", "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIAs1 ssh@example.org"
	conn := bmcv1alpha2.Connection{Host: "10.0.0.20", CredentialsSecretRef: &bmcv1alpha2.CredentialsSecretReference{Name: "hw-creds"}}
	hardware := func(console, ssh []string, serialConsole bool) *v1alpha2.Hardware {
		hw := createdAsV1Alpha1(t, hardwareWithBMCRef("", ssh...))
		hw.Spec.BMC = &v1alpha2.HardwareBMC{Connection: conn}
		if serialConsole {
			hw.Spec.BMC.SerialConsole = &v1alpha2.SerialConsole{AuthorizedKeys: console}
		}
		return hw
	}
	tests := map[string]struct {
		hw   *v1alpha2.Hardware
		want []string
	}{
		"serial console keys win":            {hw: hardware([]string{console}, []string{ssh}, true), want: []string{console}},
		"ssh_keys without a serial console":  {hw: hardware(nil, []string{ssh}, false), want: []string{ssh}},
		"ssh_keys when the console has none": {hw: hardware([]string{}, []string{ssh}, true), want: []string{ssh}},
		"serial console keys only":           {hw: hardware([]string{console}, nil, true), want: []string{console}},
		"no keys":                            {hw: hardware(nil, nil, false)},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			b := newFakeBackend(t, Backend{}, tt.hw, bmcCredentials("hw-creds"))
			got, err := b.FilterBMCMachine(context.Background(), data.HardwareFilter{ByName: tt.hw.Name})
			if err != nil {
				t.Fatal(err)
			}
			if diff := cmp.Diff(tt.want, got.SSHPublicKeys); diff != "" {
				t.Fatalf("keys (-want +got):\n%s", diff)
			}
		})
	}
}
