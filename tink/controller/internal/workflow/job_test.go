package workflow

import (
	"context"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"
	"github.com/tinkerbell/tinkerbell/api/v1alpha1/bmc"
	v1alpha1 "github.com/tinkerbell/tinkerbell/api/v1alpha1/tinkerbell"
	v1alpha2 "github.com/tinkerbell/tinkerbell/api/v1alpha2/tinkerbell"
	bmcv1alpha2 "github.com/tinkerbell/tinkerbell/api/v1alpha2/tinkerbell/bmc"
	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

// workflowWithJobs returns a Workflow whose one status task holds jobs in its boot status.
func workflowWithJobs(jobs map[string]v1alpha2.JobStatus) *v1alpha2.Workflow {
	return &v1alpha2.Workflow{
		ObjectMeta: metav1.ObjectMeta{Name: "test-workflow", Namespace: "default", UID: "test-workflow-uid"},
		Status: v1alpha2.WorkflowStatus{
			Tasks: []v1alpha2.WorkflowTaskStatus{{Name: "t", Boot: &v1alpha2.BootStatus{Jobs: jobs}}},
		},
	}
}

func TestHandleJob(t *testing.T) {
	machineHardware := &v1alpha1.Hardware{
		ObjectMeta: metav1.ObjectMeta{Name: "test-hardware", Namespace: "default"},
		Spec: v1alpha1.HardwareSpec{
			BMCRef: &v1.TypedLocalObjectReference{Name: "test-bmc", Kind: "machine.bmc.tinkerbell.org"},
		},
	}
	tests := map[string]struct {
		jobs     map[string]v1alpha2.JobStatus
		wantJobs map[string]v1alpha2.JobStatus
		hardware *v1alpha1.Hardware
		actions  []bmc.Action
		name     jobName
		// wantError is true when handleJob should fail.
		wantError  bool
		wantResult reconcile.Result
		job        *bmc.Job
	}{
		"existing job deleted, new job already created and completed": {
			jobs:       map[string]v1alpha2.JobStatus{jobNameNetboot.String(): {ExistingJobDeleted: true, UID: types.UID("1234"), Complete: true}},
			wantJobs:   map[string]v1alpha2.JobStatus{jobNameNetboot.String(): {ExistingJobDeleted: true, UID: types.UID("1234"), Complete: true}},
			hardware:   machineHardware,
			name:       jobNameNetboot,
			wantResult: reconcile.Result{Requeue: true},
		},
		"no status entry yet": {
			jobs:       map[string]v1alpha2.JobStatus{},
			wantJobs:   map[string]v1alpha2.JobStatus{jobNameNetboot.String(): {ExistingJobDeleted: true}},
			name:       jobNameNetboot,
			hardware:   new(v1alpha1.Hardware),
			wantResult: reconcile.Result{Requeue: true},
		},
		"existing job not deleted": {
			jobs:       map[string]v1alpha2.JobStatus{jobNameNetboot.String(): {}},
			wantJobs:   map[string]v1alpha2.JobStatus{jobNameNetboot.String(): {ExistingJobDeleted: true}},
			name:       jobNameNetboot,
			hardware:   new(v1alpha1.Hardware),
			wantResult: reconcile.Result{Requeue: true},
		},
		"create new job": {
			jobs:       map[string]v1alpha2.JobStatus{jobNameNetboot.String(): {ExistingJobDeleted: true}},
			wantJobs:   map[string]v1alpha2.JobStatus{jobNameNetboot.String(): {ExistingJobDeleted: true}},
			hardware:   machineHardware,
			actions:    []bmc.Action{{PowerAction: toPtr(bmc.PowerOn)}},
			name:       jobNameNetboot,
			wantResult: reconcile.Result{Requeue: true},
		},
		"existing job running, track status": {
			jobs:       map[string]v1alpha2.JobStatus{jobNameNetboot.String(): {ExistingJobDeleted: true, UID: types.UID("1234")}},
			wantJobs:   map[string]v1alpha2.JobStatus{jobNameNetboot.String(): {ExistingJobDeleted: true, UID: types.UID("1234"), Complete: true}},
			hardware:   new(v1alpha1.Hardware),
			actions:    []bmc.Action{},
			name:       jobNameNetboot,
			wantResult: reconcile.Result{},
			job: &bmc.Job{
				ObjectMeta: metav1.ObjectMeta{Name: jobNameNetboot.String(), Namespace: "default", UID: types.UID("1234")},
				Status:     bmc.JobStatus{Conditions: []bmc.JobCondition{{Type: bmc.JobCompleted, Status: bmc.ConditionTrue}}},
			},
		},
		"existing job failed": {
			jobs:      map[string]v1alpha2.JobStatus{jobNameNetboot.String(): {ExistingJobDeleted: true, UID: types.UID("1234")}},
			wantJobs:  map[string]v1alpha2.JobStatus{jobNameNetboot.String(): {ExistingJobDeleted: true, UID: types.UID("1234")}},
			hardware:  new(v1alpha1.Hardware),
			name:      jobNameNetboot,
			wantError: true,
			job: &bmc.Job{
				ObjectMeta: metav1.ObjectMeta{Name: jobNameNetboot.String(), Namespace: "default", UID: types.UID("1234")},
				Status:     bmc.JobStatus{Conditions: []bmc.JobCondition{{Type: bmc.JobFailed, Status: bmc.ConditionTrue}}},
			},
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			wf := workflowWithJobs(tc.jobs)
			builder := fake.NewClientBuilder().WithScheme(runtimescheme)
			if tc.hardware.Name != "" {
				builder = builder.WithObjects(v2(t, tc.hardware))
			}
			if tc.job != nil {
				builder = builder.WithObjects(v2(t, tc.job))
			}
			s := &state{
				workflow: wf,
				client:   builder.Build(),
			}
			ctx := context.Background()
			r, err := s.handleJob(ctx, v1alpha2.SimpleReference{Name: "test-hardware"}, operationsOf(t, tc.actions), tc.name)
			if (err != nil) != tc.wantError {
				t.Errorf("expected error: %v, got: %v", tc.wantError, err)
			}
			if diff := cmp.Diff(tc.wantResult, r); diff != "" {
				t.Errorf("unexpected result (-want +got):\n%s", diff)
			}
			if diff := cmp.Diff(tc.wantJobs, wf.Status.Tasks[0].Boot.Jobs); diff != "" {
				t.Errorf("unexpected jobs (-want +got):\n%s", diff)
			}
		})
	}
}

// operationsOf returns v1alpha1 BMC actions as the v1alpha2 operations they convert to.
func operationsOf(t *testing.T, actions []bmc.Action) []bmcv1alpha2.Operation {
	t.Helper()
	job := &bmcv1alpha2.Job{}
	if err := (&bmc.Job{Spec: bmc.JobSpec{Tasks: actions}}).ConvertTo(job); err != nil {
		t.Fatal(err)
	}
	return job.Spec.Operations
}

// TestCreateJobBMC verifies a Job runs against the BMC v1alpha1 used for Hardware created through v1alpha1,
// its bmc Machine, and against spec.bmc for other Hardware.
func TestCreateJobBMC(t *testing.T) {
	ops := operationsOf(t, []bmc.Action{
		{PowerAction: toPtr(bmc.PowerHardOff)},
		{OneTimeBootDeviceAction: &bmc.OneTimeBootDeviceAction{Devices: []bmc.BootDevice{bmc.PXE}, EFIBoot: true}},
		{PowerAction: toPtr(bmc.PowerOn)},
	})
	machineHardware := v2(t, &v1alpha1.Hardware{
		ObjectMeta: metav1.ObjectMeta{Name: "machine-hw", Namespace: "default"},
		Spec:       v1alpha1.HardwareSpec{BMCRef: &v1.TypedLocalObjectReference{Name: "test-bmc", Kind: "machine.bmc.tinkerbell.org"}},
	})
	nativeHardware := &v1alpha2.Hardware{
		ObjectMeta: metav1.ObjectMeta{Name: "native-hw", Namespace: "default"},
		Spec:       v1alpha2.HardwareSpec{BMC: &v1alpha2.HardwareBMC{Connection: bmcv1alpha2.Connection{Host: "10.0.0.1"}}},
	}
	noBMC := &v1alpha2.Hardware{ObjectMeta: metav1.ObjectMeta{Name: "no-bmc", Namespace: "default"}}

	tests := map[string]struct {
		hardware string
		wantErr  bool
		// want is the Job as a v1alpha1 client reads it.
		wantV1 bmc.JobSpec
		// wantHardwareRef is the v1alpha2 Job's hardwareRef.
		wantHardwareRef *bmcv1alpha2.SimpleReference
	}{
		"v1alpha1 Hardware uses its Machine": {
			hardware: "machine-hw",
			wantV1: bmc.JobSpec{
				MachineRef: bmc.MachineRef{Name: "test-bmc", Namespace: "default"},
				Tasks: []bmc.Action{
					{PowerAction: toPtr(bmc.PowerHardOff)},
					{BootDevice: &bmc.BootDeviceConfig{Device: bmc.PXE, EFIBoot: true}},
					{PowerAction: toPtr(bmc.PowerOn)},
				},
			},
		},
		"v1alpha2 Hardware uses spec.bmc": {
			hardware:        "native-hw",
			wantHardwareRef: &bmcv1alpha2.SimpleReference{Name: "native-hw"},
		},
		"Hardware without a BMC": {
			hardware: "no-bmc",
			wantErr:  true,
		},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			wf := workflowWithJobs(nil)
			wf.Name, wf.UID = "wf", "wf-uid"
			s := &state{workflow: wf, client: GetFakeClientBuilder().WithObjects(machineHardware, nativeHardware, noBMC).Build()}
			_, err := s.createJob(context.Background(), v1alpha2.SimpleReference{Name: tt.hardware}, ops, "netboot-wf")
			if tt.wantErr {
				if err == nil || !strings.Contains(err.Error(), "does not have a BMC") {
					t.Fatalf("err = %v, want no BMC", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			job := &bmcv1alpha2.Job{}
			if err := s.client.Get(context.Background(), types.NamespacedName{Name: "netboot-wf", Namespace: "default"}, job); err != nil {
				t.Fatal(err)
			}
			if ref := metav1.GetControllerOf(job); ref == nil || ref.UID != wf.UID || ref.Kind != "Workflow" || ref.APIVersion != v1alpha2.GroupVersion.String() {
				t.Errorf("Job controller = %+v, want the Workflow", ref)
			}
			if diff := cmp.Diff(tt.wantHardwareRef, job.Spec.HardwareRef); diff != "" {
				t.Errorf("hardwareRef (-want +got):\n%s", diff)
			}
			if tt.wantV1.MachineRef.Name != "" {
				v1Job := &bmc.Job{}
				if err := v1Job.ConvertFrom(job); err != nil {
					t.Fatal(err)
				}
				if diff := cmp.Diff(tt.wantV1, v1Job.Spec); diff != "" {
					t.Errorf("Job as v1alpha1 (-want +got):\n%s", diff)
				}
			}
		})
	}
}

// TestHandleJobFreshWorkflowKeepsItsOwnJob drives a fresh Workflow (no status entry for the Job
// yet) through consecutive reconciles and asserts the Job handleJob creates is never deleted.
// Gating cleanup on the status entry existing used to skip it on the first reconcile, create
// the Job, record its UID on the second, then delete that same Job on the third and create a
// replacement - leaving the first Job's Tasks (already started by rufio) orphaned and colliding
// by name with the replacement Job's Tasks.
func TestHandleJobFreshWorkflowKeepsItsOwnJob(t *testing.T) {
	hw := v2(t, &v1alpha1.Hardware{
		ObjectMeta: metav1.ObjectMeta{Name: "test-hardware", Namespace: "default"},
		Spec: v1alpha1.HardwareSpec{
			BMCRef: &v1.TypedLocalObjectReference{Name: "test-bmc", Kind: "machine.bmc.tinkerbell.org"},
		},
	})
	wf := workflowWithJobs(nil)

	jobDeletes := 0
	base := fake.NewClientBuilder().WithScheme(runtimescheme).
		WithStatusSubresource(&v1alpha2.Workflow{}, &bmcv1alpha2.Job{}).
		WithObjects(hw, wf.DeepCopy()).
		Build()
	clnt := interceptor.NewClient(base, interceptor.Funcs{
		// The fake client doesn't assign UIDs; handleJob relies on them to tell Jobs apart.
		Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			if obj.GetUID() == "" {
				obj.SetUID(types.UID(obj.GetName() + "-uid"))
			}
			return c.Create(ctx, obj, opts...)
		},
		Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
			err := c.Delete(ctx, obj, opts...)
			if _, ok := obj.(*bmcv1alpha2.Job); ok && err == nil {
				jobDeletes++
			}
			return err
		},
	})

	s := &state{workflow: wf, client: clnt}
	ctx := context.Background()
	ops := operationsOf(t, []bmc.Action{{PowerAction: toPtr(bmc.PowerHardOff)}})
	hwRef := v1alpha2.SimpleReference{Name: "test-hardware"}

	// Cleanup, creation, UID recording. Without the fix, the third reconcile is the one that
	// deletes the Job created by the first.
	for i := range 3 {
		if _, err := s.handleJob(ctx, hwRef, ops, jobNameNetboot); err != nil {
			t.Fatalf("reconcile %d: unexpected error: %v", i+1, err)
		}
	}

	if jobDeletes != 0 {
		t.Fatalf("handleJob deleted %d Job(s) while setting up a fresh Workflow; it must never delete the Job it created", jobDeletes)
	}

	status := s.job(jobNameNetboot)
	if status.UID == "" {
		t.Fatal("expected the created Job's UID to be recorded in the Workflow status")
	}
	job := &bmcv1alpha2.Job{}
	if err := clnt.Get(ctx, client.ObjectKey{Name: jobNameNetboot.String(), Namespace: "default"}, job); err != nil {
		t.Fatalf("getting job: %v", err)
	}
	if job.UID != status.UID {
		t.Fatalf("Workflow status tracks Job UID %q, but the live Job's UID is %q", status.UID, job.UID)
	}
}

func toPtr[T any](v T) *T {
	return &v
}
