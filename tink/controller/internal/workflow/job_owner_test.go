package workflow

import (
	"context"
	"testing"

	"github.com/google/go-cmp/cmp"
	"github.com/tinkerbell/tinkerbell/api/v1alpha1/bmc"
	v1alpha1 "github.com/tinkerbell/tinkerbell/api/v1alpha1/tinkerbell"
	v1alpha2 "github.com/tinkerbell/tinkerbell/api/v1alpha2/tinkerbell"
	bmcv1alpha2 "github.com/tinkerbell/tinkerbell/api/v1alpha2/tinkerbell/bmc"
	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

// TestCreateJobOwnerReference checks the owner reference of a created Job against a Workflow without
// TypeMeta, which is how a typed client returns it unless it comes from the manager's cache. The
// owner reference must still name the Workflow's kind and group version.
func TestCreateJobOwnerReference(t *testing.T) {
	hw := v2(t, &v1alpha1.Hardware{
		ObjectMeta: metav1.ObjectMeta{Name: "test-hardware", Namespace: "default"},
		Spec: v1alpha1.HardwareSpec{
			BMCRef: &v1.TypedLocalObjectReference{Name: "test-bmc", Kind: "machine.bmc.tinkerbell.org"},
		},
	})
	wf := workflowWithJobs(nil)
	wf.UID = "workflow-uid"
	cc := fake.NewClientBuilder().WithScheme(runtimescheme).WithObjects(hw).Build()
	s := &state{client: cc, workflow: wf}

	ops := operationsOf(t, []bmc.Action{{PowerAction: toPtr(bmc.PowerOn)}})
	if _, err := s.createJob(context.Background(), v1alpha2.SimpleReference{Name: "test-hardware"}, ops, jobNameNetboot); err != nil {
		t.Fatalf("createJob() error = %v", err)
	}

	job := &bmcv1alpha2.Job{}
	if err := cc.Get(context.Background(), client.ObjectKey{Name: jobNameNetboot.String(), Namespace: wf.Namespace}, job); err != nil {
		t.Fatalf("failed to get the created Job: %v", err)
	}
	want := []metav1.OwnerReference{{
		APIVersion: v1alpha2.GroupVersion.String(),
		Kind:       "Workflow",
		Name:       wf.Name,
		UID:        wf.UID,
		Controller: toPtr(true),
	}}
	if diff := cmp.Diff(want, job.OwnerReferences); diff != "" {
		t.Errorf("unexpected owner references (-want +got):\n%s", diff)
	}
}
