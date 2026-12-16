package conversion

import (
	"testing"

	"github.com/tinkerbell/tinkerbell/api/internal/convert"

	"github.com/google/go-cmp/cmp"
	bmcv1 "github.com/tinkerbell/tinkerbell/api/v1alpha1/bmc"
	bmcv2 "github.com/tinkerbell/tinkerbell/api/v1alpha2/tinkerbell/bmc"
	corev1 "k8s.io/api/core/v1"
)

// TestMachineConnectionKeepsDisableEtagMatch checks that a v1alpha1 Machine's redfish.disableEtagMatch
// reaches Hardware.spec.bmc and the connection of Jobs and Tasks as redfish.etagMatchDisabled.
func TestMachineConnectionKeepsDisableEtagMatch(t *testing.T) {
	got, err := MachineConnectionToV1Alpha2(bmcv1.Connection{
		Host:            "10.0.80.1",
		AuthSecretRef:   corev1.SecretReference{Name: "creds", Namespace: "tink"},
		ProviderOptions: &bmcv1.ProviderOptions{Redfish: &bmcv1.RedfishOptions{Port: 8443, DisableEtagMatch: true}},
	}, "tink")
	if err != nil {
		t.Fatal(err)
	}
	want := &bmcv2.RedfishOptions{Port: 8443, EtagMatchDisabled: convert.Ptr(true)}
	if d := cmp.Diff(want, got.ProviderOptions.Redfish); d != "" {
		t.Errorf("redfish options (-want +got):\n%s", d)
	}
}

// TestMachineConnectionInNamespace checks that Secret references without a namespace refer to the
// namespace of the object holding the connection, and that one in another namespace, which v1alpha2
// cannot name, is refused rather than pointed at a Secret of the same name here.
func TestMachineConnectionInNamespace(t *testing.T) {
	in := bmcv1.Connection{
		Host:          "10.0.80.1",
		AuthSecretRef: corev1.SecretReference{Name: "creds"},
		ProviderOptions: &bmcv1.ProviderOptions{RPC: &bmcv1.RPCOptions{
			ConsumerURL: "http://consumer",
			HMAC: &bmcv1.HMACOpts{Secrets: bmcv1.HMACSecrets{
				"sha256": {{Name: "bare"}, {Name: "same", Namespace: "tink"}},
			}},
		}},
	}
	got, err := MachineConnectionToV1Alpha2(in, "tink")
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
	if _, err := MachineConnectionToV1Alpha2(elsewhere, "tink"); !IsNotConvertible(err) {
		t.Errorf("credentials in another namespace: want NotConvertibleError, got %v", err)
	}
	elsewhere = in
	elsewhere.ProviderOptions = &bmcv1.ProviderOptions{RPC: &bmcv1.RPCOptions{
		ConsumerURL: "http://consumer",
		HMAC:        &bmcv1.HMACOpts{Secrets: bmcv1.HMACSecrets{"sha256": {{Name: "other", Namespace: "elsewhere"}}}},
	}}
	if _, err := MachineConnectionToV1Alpha2(elsewhere, "tink"); !IsNotConvertible(err) {
		t.Errorf("HMAC Secret in another namespace: want NotConvertibleError, got %v", err)
	}

	// No credentials, no name to invent.
	empty, err := MachineConnectionToV1Alpha2(bmcv1.Connection{Host: "h"}, "tink")
	if err != nil {
		t.Fatal(err)
	}
	if empty.CredentialsSecretRef != nil {
		t.Errorf("credentialsSecretRef = %+v, want nil", empty.CredentialsSecretRef)
	}
}
