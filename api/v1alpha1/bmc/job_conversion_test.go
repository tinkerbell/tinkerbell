package bmc

import (
	"encoding/json"
	"testing"

	"github.com/google/go-cmp/cmp/cmpopts"
	"github.com/tinkerbell/tinkerbell/api/internal/convert"

	"github.com/google/go-cmp/cmp"
	bmcv2 "github.com/tinkerbell/tinkerbell/api/v1alpha2/tinkerbell/bmc"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// secureBootActions has every operation a Secure Boot action can be.
func secureBootActions() []Action {
	cert := &SecureBootCertificateImportAction{
		Database:                   "db",
		CertificatePEMConfigMapRef: ConfigMapKeyReference{Name: "certs", Key: "db.pem"},
	}
	return []Action{
		{SecureBoot: &SecureBootAction{Enable: convert.Ptr(true)}},
		{SecureBoot: &SecureBootAction{Enable: convert.Ptr(false)}},
		{SecureBoot: &SecureBootAction{AllowCustomKeys: convert.Ptr(true)}},
		{SecureBoot: &SecureBootAction{ResetKeys: &SecureBootResetKeysAction{ResetType: "DeletePK"}}},
		{SecureBoot: &SecureBootAction{DatabaseResetKeys: &SecureBootDatabaseResetKeysAction{Database: "dbx", ResetType: "DeleteAllKeys"}}},
		{SecureBoot: &SecureBootAction{CertificateImport: cert}},
	}
}

// TestSecureBootOperations checks that a v1alpha1 secureBoot action reaches v1alpha2 and comes back
// without the stash that hides a lossy mapping: each action is one operation.
func TestSecureBootOperations(t *testing.T) {
	actions := secureBootActions()
	ops := ActionsToV1Alpha2Operations(actions)
	if len(ops) != len(actions) {
		t.Fatalf("got %d operations for %d actions", len(ops), len(actions))
	}
	for i, op := range ops {
		if op.SecureBoot == nil {
			t.Errorf("operation %d has no secureBoot: %+v", i, op)
		}
	}
	if got := ops[5].SecureBoot.CertificateImport; got == nil || got.CertificatePEMConfigMapRef != (bmcv2.ConfigMapKeyReference{Name: "certs", Key: "db.pem"}) || got.Database != "db" {
		t.Errorf("certificateImport = %+v", got)
	}
	if d := cmp.Diff(actions, OperationsToV1Alpha1Actions(ops), cmpOpts...); d != "" {
		t.Errorf("actions after a round trip (-want +got):\n%s", d)
	}
}

// TestSecureBootJobWithoutStash converts Jobs whose other version has no record of them: a v1alpha1
// Job reaches v1alpha2 with its operations, and a v1alpha2 Job created there shows its secureBoot
// operations to a v1alpha1 client.
func TestSecureBootJobWithoutStash(t *testing.T) {
	v1 := &Job{
		TypeMeta:   metav1.TypeMeta{APIVersion: "bmc.tinkerbell.org/v1alpha1", Kind: "Job"},
		ObjectMeta: metav1.ObjectMeta{Name: "sb", Namespace: "tink"},
		Spec: JobSpec{
			MachineRef: MachineRef{Name: "m1", Namespace: "tink"},
			Tasks:      secureBootActions(),
		},
	}
	hub := &bmcv2.Job{}
	if err := apiRoundTrip(t, v1).ConvertTo(hub); err != nil {
		t.Fatal(err)
	}
	if len(hub.Spec.Operations) != len(v1.Spec.Tasks) || hub.Spec.Operations[0].SecureBoot == nil || !*hub.Spec.Operations[0].SecureBoot.Enabled {
		t.Fatalf("v1alpha2 operations: %+v", hub.Spec.Operations)
	}

	v2 := &bmcv2.Job{
		TypeMeta:   metav1.TypeMeta{APIVersion: "bmc.tinkerbell.org/v1alpha2", Kind: "Job"},
		ObjectMeta: metav1.ObjectMeta{Name: "sb2", Namespace: "tink"},
		Spec: bmcv2.JobSpec{
			HardwareRef: &bmcv2.SimpleReference{Name: "hw"},
			Operations:  ActionsToV1Alpha2Operations(secureBootActions()),
		},
	}
	spoke := &Job{}
	if err := spoke.ConvertFrom(apiRoundTrip(t, v2)); err != nil {
		t.Fatal(err)
	}
	if d := cmp.Diff(secureBootActions(), spoke.Spec.Tasks, cmpOpts...); d != "" {
		t.Errorf("v1alpha1 tasks of a v1alpha2 Job (-want +got):\n%s", d)
	}
}

// TestSecureBootCustomboot checks the same conversion for the actions of a Workflow's customboot.
func TestSecureBootCustomboot(t *testing.T) {
	pre := secureBootActions()[:2]
	post := secureBootActions()[5:]
	ops := ActionsToV1Alpha2Operations(pre)
	ops = append(ops, ActionsToV1Alpha2Operations(post)...)
	if len(ops) != 3 {
		t.Fatalf("got %d operations", len(ops))
	}
	if d := cmp.Diff(append(append([]Action{}, pre...), post...), OperationsToV1Alpha1Actions(ops), cmpOpts...); d != "" {
		t.Errorf("(-want +got):\n%s", d)
	}
}

func TestActionsToV1Alpha2Operations(t *testing.T) {
	on := PowerOn
	ops := ActionsToV1Alpha2Operations([]Action{{PowerAction: &on}})
	if len(ops) != 1 || ops[0].Power == nil || *ops[0].Power != bmcv2.PowerOperationOn {
		t.Fatalf("ops = %+v", ops)
	}
}

var cmpOpts = []cmp.Option{cmpopts.EquateEmpty()}

// apiRoundTrip returns in as the API server hands it to the conversion webhook: decoded from JSON.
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
