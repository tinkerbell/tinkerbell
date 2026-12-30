package bmc

import (
	"testing"

	"github.com/google/go-cmp/cmp"
	"github.com/tinkerbell/tinkerbell/api/internal/convert"
	bmcv2 "github.com/tinkerbell/tinkerbell/api/v1alpha2/tinkerbell/bmc"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// connectionInTink converts c as the connection of an object in the tink namespace.
func connectionInTink(c Connection) (*bmcv2.Connection, error) {
	out := &bmcv2.Connection{}
	if err := Convert_v1alpha1_Connection_To_v1alpha2_Connection(&c, out, convert.WithNamespace(nil, "tink")); err != nil {
		return nil, err
	}
	return out, nil
}

// A Task's connection is in the Task's namespace, as a Machine's is in the Machine's.
func TestTaskToConnection(t *testing.T) {
	task := &Task{
		ObjectMeta: metav1.ObjectMeta{Namespace: "tink", Name: "power-on"},
		Spec: TaskSpec{Connection: Connection{
			Host: "10.0.80.1", InsecureTLS: true,
			AuthSecretRef:   corev1.SecretReference{Name: "creds", Namespace: "tink"},
			ProviderOptions: &ProviderOptions{Redfish: &RedfishOptions{Port: 8443}},
		}},
	}
	got := &bmcv2.Connection{Host: "stale"}
	if err := Convert_v1alpha1_Task_To_v1alpha2_Connection(task, got, nil); err != nil {
		t.Fatal(err)
	}
	want := &bmcv2.Connection{
		Host:                 "10.0.80.1",
		TLS:                  &bmcv2.TLS{VerificationDisabled: convert.Ptr(true)},
		CredentialsSecretRef: &bmcv2.CredentialsSecretReference{Name: "creds"},
		ProviderOptions:      &bmcv2.ProviderOptions{Redfish: &bmcv2.RedfishOptions{Port: 8443}},
	}
	if d := cmp.Diff(want, got); d != "" {
		t.Errorf("(-want +got):\n%s", d)
	}

	// A Secret in another namespace is not one v1alpha2 can name.
	task.Spec.Connection.AuthSecretRef.Namespace = "elsewhere"
	if err := Convert_v1alpha1_Task_To_v1alpha2_Connection(task, got, nil); !convert.IsNotConvertible(err) {
		t.Errorf("credentials in another namespace: want NotConvertibleError, got %v", err)
	}
}

// TestConnectionKeepsDisableEtagMatch checks that a v1alpha1 Machine's redfish.disableEtagMatch
// reaches Hardware.spec.bmc and the connection of Jobs and Tasks as redfish.etagMatchDisabled.
func TestConnectionKeepsDisableEtagMatch(t *testing.T) {
	got, err := connectionInTink(Connection{
		Host:            "10.0.80.1",
		AuthSecretRef:   corev1.SecretReference{Name: "creds", Namespace: "tink"},
		ProviderOptions: &ProviderOptions{Redfish: &RedfishOptions{Port: 8443, DisableEtagMatch: true}},
	})
	if err != nil {
		t.Fatal(err)
	}
	want := &bmcv2.RedfishOptions{Port: 8443, EtagMatchDisabled: convert.Ptr(true)}
	if d := cmp.Diff(want, got.ProviderOptions.Redfish); d != "" {
		t.Errorf("redfish options (-want +got):\n%s", d)
	}
}

// TestConnectionInNamespace checks that Secret references without a namespace refer to the
// namespace of the object holding the connection, and that one in another namespace, which v1alpha2
// cannot name, is refused rather than pointed at a Secret of the same name here.
func TestConnectionInNamespace(t *testing.T) {
	in := Connection{
		Host:          "10.0.80.1",
		AuthSecretRef: corev1.SecretReference{Name: "creds"},
		ProviderOptions: &ProviderOptions{RPC: &RPCOptions{
			ConsumerURL: "http://consumer",
			HMAC: &HMACOpts{Secrets: HMACSecrets{
				"sha256": {{Name: "bare"}, {Name: "same", Namespace: "tink"}},
			}},
		}},
	}
	got, err := connectionInTink(in)
	if err != nil {
		t.Fatal(err)
	}
	if want := (&bmcv2.CredentialsSecretReference{Name: "creds"}); !cmp.Equal(got.CredentialsSecretRef, want) {
		t.Errorf("credentialsSecretRef = %+v, want %+v", got.CredentialsSecretRef, want)
	}
	wantSecrets := bmcv2.HMACSecretRefs{"sha256": {{Name: "bare", Key: "secret"}, {Name: "same", Key: "secret"}}}
	if d := cmp.Diff(wantSecrets, got.ProviderOptions.RPC.HMAC.SecretRefs); d != "" {
		t.Errorf("hmac secretRefs (-want +got):\n%s", d)
	}
	// The input is not changed.
	if in.AuthSecretRef.Namespace != "" || in.ProviderOptions.RPC.HMAC.Secrets["sha256"][0].Namespace != "" {
		t.Errorf("the connection passed in was changed: %+v", in)
	}

	// Another namespace: not convertible, for the credentials and for the HMAC Secrets.
	elsewhere := in
	elsewhere.AuthSecretRef = corev1.SecretReference{Name: "creds", Namespace: "elsewhere"}
	if _, err := connectionInTink(elsewhere); !convert.IsNotConvertible(err) {
		t.Errorf("credentials in another namespace: want NotConvertibleError, got %v", err)
	}
	elsewhere = in
	elsewhere.ProviderOptions = &ProviderOptions{RPC: &RPCOptions{
		ConsumerURL: "http://consumer",
		HMAC:        &HMACOpts{Secrets: HMACSecrets{"sha256": {{Name: "other", Namespace: "elsewhere"}}}},
	}}
	if _, err := connectionInTink(elsewhere); !convert.IsNotConvertible(err) {
		t.Errorf("HMAC Secret in another namespace: want NotConvertibleError, got %v", err)
	}

	// No credentials, no name to invent.
	empty, err := connectionInTink(Connection{Host: "h"})
	if err != nil {
		t.Fatal(err)
	}
	if empty.CredentialsSecretRef != nil {
		t.Errorf("credentialsSecretRef = %+v, want nil", empty.CredentialsSecretRef)
	}
}

func TestConnection(t *testing.T) {
	got, err := connectionInTink(Connection{
		Host: "10.0.80.1", Port: 623, InsecureTLS: true,
		AuthSecretRef: corev1.SecretReference{Name: "creds", Namespace: "tink"},
		ProviderOptions: &ProviderOptions{
			PreferredOrder: []ProviderName{"ipmi"},
			IPMITOOL:       &IPMITOOLOptions{Port: 623, CipherSuite: "17"},
			HomeAssistant:  &HomeAssistantOptions{SwitchEntityID: "switch.node1"},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	want := &bmcv2.Connection{
		Host:                 "10.0.80.1",
		TLS:                  &bmcv2.TLS{VerificationDisabled: convert.Ptr(true)},
		CredentialsSecretRef: &bmcv2.CredentialsSecretReference{Name: "creds"},
		ProviderSelection:    &bmcv2.ProviderSelection{Policy: bmcv2.ProviderSelectionPolicyPrefer, Providers: []bmcv2.ProviderName{bmcv2.ProviderNameIPMITool, bmcv2.ProviderNameIPMI}},
		ProviderOptions: &bmcv2.ProviderOptions{
			IPMITool:      &bmcv2.IPMITOOLOptions{Port: 623, CipherSuite: "17"},
			HomeAssistant: &bmcv2.HomeAssistantOptions{SwitchEntityID: "switch.node1"},
		},
	}
	if d := cmp.Diff(want, got); d != "" {
		t.Errorf("(-want +got):\n%s", d)
	}
}

// The top-level port was never read by Rufio, and it is not a provider's port: it is dropped, whatever
// providers the connection names. Only a provider's own port reaches v1alpha2.
func TestConnectionTopLevelPort(t *testing.T) {
	tests := map[string]struct {
		port int
		opts *ProviderOptions
		want *bmcv2.ProviderOptions
	}{
		"redfish only with the defaulted port": {
			port: 623,
			opts: &ProviderOptions{Providers: []ProviderName{"gofish", "dell"}},
		},
		"ipmi only with another port": {
			port: 443,
			opts: &ProviderOptions{IPMITOOL: &IPMITOOLOptions{CipherSuite: "17"}},
			want: &bmcv2.ProviderOptions{IPMITool: &bmcv2.IPMITOOLOptions{CipherSuite: "17"}},
		},
		"intelamt only": {
			port: 623,
			opts: &ProviderOptions{PreferredOrder: []ProviderName{"intelamt"}},
		},
		"its own port is kept": {
			port: 8443,
			opts: &ProviderOptions{Redfish: &RedfishOptions{Port: 443}},
			want: &bmcv2.ProviderOptions{Redfish: &bmcv2.RedfishOptions{Port: 443}},
		},
		"two providers with a port": {
			port: 8443,
			opts: &ProviderOptions{PreferredOrder: []ProviderName{"gofish", "ipmi"}},
		},
		"no provider": {port: 8443},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			got, err := connectionInTink(Connection{Host: "h", Port: tt.port, ProviderOptions: tt.opts})
			if err != nil {
				t.Fatal(err)
			}
			if d := cmp.Diff(tt.want, got.ProviderOptions); d != "" {
				t.Errorf("providerOptions (-want +got):\n%s", d)
			}
		})
	}
}

func TestConnectionProviderSelection(t *testing.T) {
	tests := map[string]struct {
		opts     *ProviderOptions
		insecure bool
		wantSel  *bmcv2.ProviderSelection
		wantTLS  *bmcv2.TLS
	}{
		"no selection": {},
		"preferred order": {
			opts:    &ProviderOptions{PreferredOrder: []ProviderName{"gofish", "ipmitool"}},
			wantSel: &bmcv2.ProviderSelection{Policy: bmcv2.ProviderSelectionPolicyPrefer, Providers: []bmcv2.ProviderName{bmcv2.ProviderNameRedfish, bmcv2.ProviderNameIPMITool}},
		},
		"ipmi names both ipmi providers": {
			opts:    &ProviderOptions{PreferredOrder: []ProviderName{"IPMI", "Dell"}},
			wantSel: &bmcv2.ProviderSelection{Policy: bmcv2.ProviderSelectionPolicyPrefer, Providers: []bmcv2.ProviderName{bmcv2.ProviderNameIPMITool, bmcv2.ProviderNameIPMI, bmcv2.ProviderNameDell}},
		},
		"providers only": {
			opts:    &ProviderOptions{Providers: []ProviderName{"redfish"}},
			wantSel: &bmcv2.ProviderSelection{Policy: bmcv2.ProviderSelectionPolicyOnly, Providers: []bmcv2.ProviderName{bmcv2.ProviderNameRedfish}},
		},
		"providers with a preferred order": {
			opts: &ProviderOptions{
				Providers:      []ProviderName{"dell", "gofish", "supermicro"},
				PreferredOrder: []ProviderName{"supermicro", "gofish"},
			},
			wantSel: &bmcv2.ProviderSelection{Policy: bmcv2.ProviderSelectionPolicyOnly, Providers: []bmcv2.ProviderName{bmcv2.ProviderNameSupermicro, bmcv2.ProviderNameRedfish, bmcv2.ProviderNameDell}},
		},
		"insecureTLS": {insecure: true, wantTLS: &bmcv2.TLS{VerificationDisabled: convert.Ptr(true)}},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			got, err := connectionInTink(Connection{
				Host: "10.0.80.1", InsecureTLS: tt.insecure, ProviderOptions: tt.opts,
			})
			if err != nil {
				t.Fatal(err)
			}
			if d := cmp.Diff(tt.wantSel, got.ProviderSelection); d != "" {
				t.Errorf("providerSelection (-want +got):\n%s", d)
			}
			if d := cmp.Diff(tt.wantTLS, got.TLS); d != "" {
				t.Errorf("tls (-want +got):\n%s", d)
			}
		})
	}

	// insecureTLS false is no tls, not an explicit verificationDisabled: false.
	got, err := connectionInTink(Connection{Host: "h", InsecureTLS: false})
	if err != nil || got.TLS != nil {
		t.Errorf("insecureTLS false: tls = %+v, err = %v; want nil", got.TLS, err)
	}
	if _, err := connectionInTink(Connection{
		Host: "h", ProviderOptions: &ProviderOptions{Providers: []ProviderName{"nonesuch"}},
	}); !convert.IsNotConvertible(err) {
		t.Errorf("an unknown provider in providers must fail, not widen the selection: %v", err)
	}
}
