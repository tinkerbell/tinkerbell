package controller_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	"github.com/tinkerbell/tinkerbell/api/conversion"
	v1alpha2 "github.com/tinkerbell/tinkerbell/api/v1alpha2/tinkerbell"
	bmcv2 "github.com/tinkerbell/tinkerbell/api/v1alpha2/tinkerbell/bmc"
	"github.com/tinkerbell/tinkerbell/rufio/internal/controller"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

// jobsHardware is a Hardware whose BMC jobs.disabled is disabled (nil: unset).
func jobsHardware(disabled *bool) *v1alpha2.Hardware {
	hw := hardwareWithConnection()
	if disabled != nil {
		hw.Spec.BMC.Jobs = &v1alpha2.BMCJobs{Disabled: disabled}
	}
	return hw
}

func hardwareJob(hw *v1alpha2.Hardware, ops ...bmcv2.Operation) *bmcv2.Job {
	job := newJob(ops...)
	job.Name = "job"
	job.CreationTimestamp = metav1.NewTime(jobEpoch.Add(-time.Minute).Truncate(time.Second))
	job.Spec.HardwareRef = &bmcv2.SimpleReference{Name: hw.Name}
	return job
}

func boolPtr(b bool) *bool { return &b }

// jobEpoch is the time the Jobs of these tests are created and started around.
var jobEpoch = time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC)

func TestJobForDisabledHardwareFails(t *testing.T) {
	hw := jobsHardware(boolPtr(true))
	job := hardwareJob(hw, powerOp(bmcv2.PowerOperationOn))
	cl := newClientBuilder().WithObjects(createSecret(), hw, job).Build()
	provider := &testProvider{Powerstate: "on", PowerSetOK: true}
	r := controller.NewJobReconciler(cl, cl, newTestClient(provider))

	_, err := r.Reconcile(context.Background(), jobRequest(job))
	if !errorsIsTerminal(err) {
		t.Fatalf("err = %v, want a terminal error", err)
	}

	got := getJob(t, cl, job)
	failed := condition(got.Status.Conditions, bmcv2.ConditionTypeFailed)
	if failed == nil || failed.Status != bmcv2.ConditionStatusTrue {
		t.Fatalf("Failed = %+v, want True", failed)
	}
	for _, want := range []string{"test-namespace/test-hw", "Job execution is disabled on its BMC"} {
		if !strings.Contains(failed.Message, want) {
			t.Errorf("message %q does not contain %q", failed.Message, want)
		}
	}
	if got.Status.CompletedOperations != 0 {
		t.Errorf("completedOperations = %d, want 0", got.Status.CompletedOperations)
	}
	if calls := mustCalls(provider); len(calls) != 0 {
		t.Errorf("BMC calls = %v, want none", calls)
	}
}

func errorsIsTerminal(err error) bool {
	return errors.Is(err, reconcile.TerminalError(nil))
}

func TestRunningJobStopsWhenHardwareJobsDisabled(t *testing.T) {
	hw := jobsHardware(boolPtr(true))
	job := hardwareJob(hw, powerOp(bmcv2.PowerOperationOn), powerOp(bmcv2.PowerOperationOff), powerOp(bmcv2.PowerOperationOn))
	// The first operation is done, the second not started: the flag flipped in between.
	job.Status.CompletedOperations = 1
	start := metav1.NewTime(jobEpoch)
	job.Status.StartTime = &start
	cl := newClientBuilder().WithObjects(createSecret(), hw, job).Build()
	provider := &testProvider{Powerstate: "on", PowerSetOK: true}
	r := controller.NewJobReconciler(cl, cl, newTestClient(provider))

	if _, err := r.Reconcile(context.Background(), jobRequest(job)); !errorsIsTerminal(err) {
		t.Fatalf("err = %v, want a terminal error", err)
	}
	got := getJob(t, cl, job)
	failed := condition(got.Status.Conditions, bmcv2.ConditionTypeFailed)
	if failed == nil || failed.Status != bmcv2.ConditionStatusTrue {
		t.Fatalf("Failed = %+v, want True", failed)
	}
	if !strings.Contains(failed.Message, "1 of 3 operations completed") {
		t.Errorf("message %q does not say 1 of 3 operations completed", failed.Message)
	}
	if got.Status.CompletedOperations != 1 {
		t.Errorf("completedOperations = %d, want 1", got.Status.CompletedOperations)
	}
	if calls := mustCalls(provider); len(calls) != 0 {
		t.Errorf("BMC calls = %v, want none", calls)
	}
}

// An operation that was performed is waited for, not interrupted; the next one is not performed.
func TestRunningJobFinishesItsPerformedOperationBeforeStopping(t *testing.T) {
	hw := jobsHardware(boolPtr(true))
	job := hardwareJob(hw, powerOp(bmcv2.PowerOperationOn), powerOp(bmcv2.PowerOperationOff))
	start := metav1.NewTime(jobEpoch)
	job.Status.StartTime = &start
	job.Status.Conditions = []bmcv2.Condition{{
		Type: bmcv2.ConditionTypeRunning, Status: bmcv2.ConditionStatusTrue, LastUpdateTime: metav1.NewTime(time.Now()),
	}}
	cl := newClientBuilder().WithObjects(createSecret(), hw, job).Build()
	provider := &testProvider{Powerstate: "on", PowerSetOK: true}
	r := controller.NewJobReconciler(cl, cl, newTestClient(provider))

	if _, err := r.Reconcile(context.Background(), jobRequest(job)); !errorsIsTerminal(err) {
		t.Fatalf("err = %v, want a terminal error", err)
	}
	got := getJob(t, cl, job)
	if got.Status.CompletedOperations != 1 {
		t.Errorf("completedOperations = %d, want the performed operation finished", got.Status.CompletedOperations)
	}
	failed := condition(got.Status.Conditions, bmcv2.ConditionTypeFailed)
	if failed == nil || !strings.Contains(failed.Message, "1 of 2 operations completed") {
		t.Errorf("Failed = %+v, want a stop after 1 of 2", failed)
	}
	if diff := cmp.Diff([]string{"PowerStateGet"}, mustCalls(provider)); diff != "" {
		t.Errorf("BMC calls (-want +got):\n%s", diff)
	}
}

func TestJobForHardwareWithJobsEnabledRuns(t *testing.T) {
	for name, disabled := range map[string]*bool{"unset": nil, "false": boolPtr(false)} {
		t.Run(name, func(t *testing.T) {
			hw := jobsHardware(disabled)
			job := hardwareJob(hw, powerOp(bmcv2.PowerOperationOn))
			cl := newClientBuilder().WithObjects(createSecret(), hw, job).Build()
			provider := &testProvider{Powerstate: "on", PowerSetOK: true}
			r := controller.NewJobReconciler(cl, cl, newTestClient(provider))

			if _, err := r.Reconcile(context.Background(), jobRequest(job)); err != nil {
				t.Fatal(err)
			}
			if !bmcv2.HasConditionStatus(getJob(t, cl, job).Status.Conditions, bmcv2.ConditionTypeCompleted, bmcv2.ConditionStatusTrue) {
				t.Error("the Job did not complete")
			}
		})
	}
}

// A Job of a v1alpha1 Machine has no Hardware to say its Jobs are disabled.
func TestJobForMachineIgnoresHardwareJobsDisabled(t *testing.T) {
	hw := translatedHardware(t)
	hw.Spec.BMC.Jobs = &v1alpha2.BMCJobs{Disabled: boolPtr(true)}
	job := newJob(powerOp(bmcv2.PowerOperationOn))
	job.Annotations = map[string]string{conversion.AnnotationMachine: "test-namespace/test-bm"}
	cl := newClientBuilder().WithObjects(createSecret(), createMachine(), job).Build()
	provider := &testProvider{Powerstate: "on", PowerSetOK: true}
	r := controller.NewJobReconciler(cl, cl, newTestClient(provider))

	if _, err := r.Reconcile(context.Background(), jobRequest(job)); err != nil {
		t.Fatal(err)
	}
	if !bmcv2.HasConditionStatus(getJob(t, cl, job).Status.Conditions, bmcv2.ConditionTypeCompleted, bmcv2.ConditionStatusTrue) {
		t.Error("the Job did not complete")
	}
}
