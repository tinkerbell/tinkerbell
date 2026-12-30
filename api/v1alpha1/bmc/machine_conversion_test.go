package bmc

import (
	"net/http"
	"testing"

	"github.com/google/go-cmp/cmp"
	"github.com/tinkerbell/tinkerbell/api/internal/convert"
	v1alpha2 "github.com/tinkerbell/tinkerbell/api/v1alpha2/tinkerbell"
	bmcv2 "github.com/tinkerbell/tinkerbell/api/v1alpha2/tinkerbell/bmc"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
)

// v1Machine is a bmc Machine whose connection has every kind of value: Secret references, booleans
// that are pointers in v1alpha2, a header, a list and a map.
func v1Machine() *Machine {
	return &Machine{
		TypeMeta:   metav1.TypeMeta{APIVersion: "bmc.tinkerbell.org/v1alpha1", Kind: "Machine"},
		ObjectMeta: metav1.ObjectMeta{Name: "hw1-bmc", Namespace: "tink"},
		Spec: MachineSpec{Connection: Connection{
			Host: "10.0.80.1", Port: 623, InsecureTLS: true,
			AuthSecretRef: corev1.SecretReference{Name: "creds", Namespace: "tink"},
			ProviderOptions: &ProviderOptions{
				PreferredOrder: []ProviderName{"gofish"},
				Redfish:        &RedfishOptions{Port: 8443, UseBasicAuth: true},
				IPMITOOL:       &IPMITOOLOptions{Port: 623, CipherSuite: "17"},
				RPC: &RPCOptions{
					ConsumerURL: "http://consumer",
					Request:     &RequestOpts{HTTPMethod: "POST", StaticHeaders: http.Header{"X-Site": {"lab"}}},
					Signature:   &SignatureOpts{HeaderName: "X-Signature", IncludedPayloadHeaders: []string{"X-Site"}},
					HMAC:        &HMACOpts{Secrets: HMACSecrets{"sha256": {{Name: "hmac"}, {Name: "hmac-next", Namespace: "tink"}}}},
				},
			},
		}},
		Status: MachineStatus{Power: On},
	}
}

// v2Connection is what v1Machine's connection is in v1alpha2.
func v2Connection() bmcv2.Connection {
	return bmcv2.Connection{
		Host:                 "10.0.80.1",
		TLS:                  &bmcv2.TLS{VerificationDisabled: convert.Ptr(true)},
		CredentialsSecretRef: &bmcv2.CredentialsSecretReference{Name: "creds"},
		ProviderSelection:    &bmcv2.ProviderSelection{Policy: bmcv2.ProviderSelectionPolicyPrefer, Providers: []bmcv2.ProviderName{bmcv2.ProviderNameRedfish}},
		ProviderOptions: &bmcv2.ProviderOptions{
			Redfish:  &bmcv2.RedfishOptions{Port: 8443, UseBasicAuth: convert.Ptr(true)},
			IPMITool: &bmcv2.IPMITOOLOptions{Port: 623, CipherSuite: "17"},
			RPC: &bmcv2.RPCOptions{
				ConsumerURL: "http://consumer",
				Request:     &bmcv2.RequestOpts{HTTPMethod: "POST", StaticHeaders: http.Header{"X-Site": {"lab"}}},
				Signature:   &bmcv2.SignatureOpts{HeaderName: "X-Signature", IncludedPayloadHeaders: []string{"X-Site"}},
				HMAC: &bmcv2.HMACOpts{SecretRefs: bmcv2.HMACSecretRefs{"sha256": {
					{Name: "hmac", Key: "secret"}, {Name: "hmac-next", Key: "secret"},
				}}},
			},
		},
	}
}

func TestMachineToHardwareBMC(t *testing.T) {
	got := &v1alpha2.HardwareBMC{}
	if err := Convert_v1alpha1_Machine_To_v1alpha2_HardwareBMC(v1Machine(), got, nil); err != nil {
		t.Fatal(err)
	}
	if d := cmp.Diff(&v1alpha2.HardwareBMC{Connection: v2Connection()}, got); d != "" {
		t.Errorf("spec.bmc of the Machine (-want +got):\n%s", d)
	}
}

// A Machine is the connection of a spec.bmc. What else a Hardware's spec.bmc holds stays as it is, and
// the connection it had is replaced, not merged with.
func TestMachineToHardwareBMCKeepsWhatAMachineHasNothingFor(t *testing.T) {
	rest := v1alpha2.HardwareBMC{
		Jobs:               &v1alpha2.BMCJobs{Disabled: convert.Ptr(true)},
		SerialConsole:      &v1alpha2.SerialConsole{AuthorizedKeys: []string{"ssh-ed25519 AAAA"}},
		VirtualMediaDevice: "USB",
	}
	got := rest.DeepCopy()
	got.Connection = bmcv2.Connection{
		Host:            "10.0.80.99",
		TLS:             &bmcv2.TLS{CABundleConfigMapRef: &bmcv2.ConfigMapKeyReference{Name: "ca", Key: "ca.crt"}},
		ProviderOptions: &bmcv2.ProviderOptions{HomeAssistant: &bmcv2.HomeAssistantOptions{SwitchEntityID: "switch.old"}},
	}
	if err := Convert_v1alpha1_Machine_To_v1alpha2_HardwareBMC(v1Machine(), got, nil); err != nil {
		t.Fatal(err)
	}
	want := rest.DeepCopy()
	want.Connection = v2Connection()
	if d := cmp.Diff(want, got); d != "" {
		t.Errorf("spec.bmc (-want +got):\n%s", d)
	}
}

// The Secrets of a v1alpha2 connection are in the namespace of the object that holds it. The custom
// conversion knows the Machine's namespace, so it refuses a Secret that is somewhere else instead of
// pointing the Hardware at a Secret of the same name next to it.
func TestMachineToHardwareBMCSecretInAnotherNamespace(t *testing.T) {
	tests := map[string]func(*Machine){
		"credentials": func(m *Machine) { m.Spec.Connection.AuthSecretRef.Namespace = "other" },
		"hmac": func(m *Machine) {
			m.Spec.Connection.ProviderOptions.RPC.HMAC.Secrets["sha256"][1].Namespace = "other"
		},
		"machine elsewhere": func(m *Machine) { m.Namespace = "other" },
	}
	for name, change := range tests {
		t.Run(name, func(t *testing.T) {
			m := v1Machine()
			change(m)
			err := Convert_v1alpha1_Machine_To_v1alpha2_HardwareBMC(m, &v1alpha2.HardwareBMC{}, nil)
			if !convert.IsNotConvertible(err) {
				t.Errorf("error = %v, want a NotConvertibleError", err)
			}
		})
	}
}

// The connection alone does not know its namespace: only a reference that names none converts.
func TestConnectionWithoutNamespace(t *testing.T) {
	m := v1Machine()
	err := Convert_v1alpha1_Connection_To_v1alpha2_Connection(&m.Spec.Connection, &bmcv2.Connection{}, nil)
	if !convert.IsNotConvertible(err) {
		t.Errorf("error = %v, want a NotConvertibleError", err)
	}

	m.Spec.Connection.AuthSecretRef.Namespace = ""
	m.Spec.Connection.ProviderOptions.RPC.HMAC.Secrets["sha256"][1].Namespace = ""
	got := &bmcv2.Connection{}
	if err := Convert_v1alpha1_Connection_To_v1alpha2_Connection(&m.Spec.Connection, got, nil); err != nil {
		t.Fatal(err)
	}
	want := v2Connection()
	if d := cmp.Diff(&want, got); d != "" {
		t.Errorf("connection (-want +got):\n%s", d)
	}
}

// The Hardware outlives the Machine it was made from: changing one must not change the other.
func TestMachineToHardwareBMCSharesNoMemory(t *testing.T) {
	m := v1Machine()
	got := &v1alpha2.HardwareBMC{}
	if err := Convert_v1alpha1_Machine_To_v1alpha2_HardwareBMC(m, got, nil); err != nil {
		t.Fatal(err)
	}
	rpc := got.ProviderOptions.RPC
	rpc.Request.StaticHeaders["X-Site"][0] = "changed"
	rpc.Request.StaticHeaders.Set("X-New", "changed")
	rpc.Signature.IncludedPayloadHeaders[0] = "changed"
	rpc.HMAC.SecretRefs["sha256"][0].Name = "changed"
	got.ProviderSelection.Providers[0] = "changed"
	if d := cmp.Diff(v1Machine(), m); d != "" {
		t.Errorf("changing the spec.bmc changed the Machine (-want +got):\n%s", d)
	}
}

// conversion-gen registers the custom conversion with the scheme next to the ones it generates, so a
// scheme with this package converts a Machine to a spec.bmc as it converts a kind to its hub.
func TestMachineToHardwareBMCIsRegistered(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	got := &v1alpha2.HardwareBMC{}
	if err := scheme.Convert(v1Machine(), got, nil); err != nil {
		t.Fatal(err)
	}
	if d := cmp.Diff(&v1alpha2.HardwareBMC{Connection: v2Connection()}, got); d != "" {
		t.Errorf("spec.bmc of the Machine (-want +got):\n%s", d)
	}

	// The conversion goes one way: nothing makes a Machine of a Hardware's spec.bmc.
	if err := scheme.Convert(got, &Machine{}, nil); err == nil {
		t.Error("a spec.bmc converted to a Machine")
	}
}
