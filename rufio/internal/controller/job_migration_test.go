package controller_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	"github.com/tinkerbell/tinkerbell/api/v1alpha1/bmc"
	bmcv2 "github.com/tinkerbell/tinkerbell/api/v1alpha2/tinkerbell/bmc"
	"github.com/tinkerbell/tinkerbell/rufio/internal/controller"
	batchv1 "k8s.io/api/batch/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

// What a bmc Task says about the action it ran.
const (
	taskNotStarted = "not started"
	taskStarted    = "started"
	taskCompleted  = "completed"
	taskFailed     = "failed"
)

// taskStart is when the Tasks of these tests started.
func taskStart() metav1.Time {
	return metav1.NewTime(time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC))
}

// legacyJob is a Job that a v1alpha1 Job controller is in the middle of: created through v1alpha1,
// which the API server stores converted to v1alpha2, started and Running. Its progress is in its Tasks.
func legacyJob(t *testing.T, actions ...bmc.Action) *bmcv2.Job {
	t.Helper()
	job := toV1Alpha2(t, v1alpha1Job(actions...))
	start := metav1.NewTime(taskStart().Add(-time.Minute))
	job.Status.StartTime = &start
	job.Status.Conditions = []bmcv2.Condition{{Type: bmcv2.ConditionTypeRunning, Status: bmcv2.ConditionStatusTrue}}
	return job
}

// taskOf is the Task a v1alpha1 Job controller created for the action at index of job, in state.
func taskOf(job *bmcv2.Job, index int, state string) *bmc.Task {
	task := &bmc.Task{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: job.Namespace,
			Name:      bmc.FormatTaskName(bmc.Job{ObjectMeta: metav1.ObjectMeta{Name: job.Name}}, index),
			Labels:    map[string]string{"owner-name": job.Name},
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion: bmc.GroupVersion.String(), Kind: "Job", Name: job.Name, UID: job.UID, Controller: toPtr(true),
			}},
		},
	}
	start, end := taskStart(), metav1.NewTime(taskStart().Add(time.Second))
	switch state {
	case taskStarted:
		task.Status.StartTime = &start
	case taskCompleted:
		task.Status.StartTime, task.Status.CompletionTime = &start, &end
		task.SetCondition(bmc.TaskCompleted, bmc.ConditionTrue)
	case taskFailed:
		task.Status.StartTime = &start
		task.SetCondition(bmc.TaskFailed, bmc.ConditionTrue, bmc.WithTaskConditionMessage("the BMC said no"))
	}
	return task
}

func powerAction(a bmc.PowerAction) bmc.Action { return bmc.Action{PowerAction: &a} }

func pxeAction() bmc.Action {
	return bmc.Action{BootDevice: &bmc.BootDeviceConfig{Device: bmc.PXE, EFIBoot: true}}
}

func listTasks(t *testing.T, c client.Client) []string {
	t.Helper()
	list := &bmc.TaskList{}
	if err := c.List(context.Background(), list); err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, task := range list.Items {
		names = append(names, task.Name)
	}
	return names
}

func TestJobMigration(t *testing.T) {
	now := time.Date(2026, 6, 7, 8, 9, 10, 0, time.UTC)
	type fixture struct {
		index int
		state string
	}
	off, on, status := powerAction(bmc.PowerHardOff), powerAction(bmc.PowerOn), powerAction(bmc.PowerStatus)
	three := []bmc.Action{off, pxeAction(), on}

	tests := map[string]struct {
		actions []bmc.Action
		tasks   []fixture
		// status changes the status the v1alpha1 Job controller left.
		status func(*bmcv2.JobStatus)

		wantCompleted int32
		// wantPerformed: the Running condition says when the operation after those was performed.
		wantPerformed  bool
		wantConditions []string
		// wantFailure is in the message of the Failed condition.
		wantFailure []string
	}{
		"the Task of the last action started: the operation is performed and not known to be done": {
			actions: three, tasks: []fixture{{0, taskCompleted}, {1, taskCompleted}, {2, taskStarted}},
			wantCompleted: 2, wantPerformed: true, wantConditions: []string{"Running=True"},
		},
		"the Task of the last action did not start: the operation is not performed": {
			actions: three, tasks: []fixture{{0, taskCompleted}, {1, taskNotStarted}},
			wantCompleted: 1, wantConditions: []string{"Running=True"},
		},
		"every Task completed, and the Job was not marked so yet": {
			actions: three, tasks: []fixture{{0, taskCompleted}, {1, taskCompleted}, {2, taskCompleted}},
			wantCompleted: 3, wantConditions: []string{"Running=True"},
		},
		"a Task failed, and the Job was not marked so yet": {
			actions: three, tasks: []fixture{{0, taskCompleted}, {1, taskFailed}},
			wantCompleted: 1, wantConditions: []string{"Running=True", "Failed=True"},
			wantFailure: []string{"operation 2 of 3", "bootDevice", "the BMC said no"},
		},
		"a failed Job that names its Task says what the Task said": {
			actions: three, tasks: []fixture{{0, taskCompleted}, {1, taskFailed}},
			status: func(s *bmcv2.JobStatus) {
				s.Conditions = append(s.Conditions, bmcv2.Condition{Type: bmcv2.ConditionTypeFailed, Status: bmcv2.ConditionStatusTrue, Message: "task test-namespace/job-task-1 failed"})
			},
			wantCompleted: 1, wantConditions: []string{"Running=True", "Failed=True"},
			wantFailure: []string{"operation 2 of 3", "the BMC said no"},
		},
		"a Job that failed for another reason keeps its message": {
			actions: three, tasks: []fixture{{0, taskCompleted}, {1, taskFailed}},
			status: func(s *bmcv2.JobStatus) {
				s.Conditions = append(s.Conditions, bmcv2.Condition{Type: bmcv2.ConditionTypeFailed, Status: bmcv2.ConditionStatusTrue, Message: "something else"})
			},
			wantCompleted: 1, wantConditions: []string{"Running=True", "Failed=True"},
			wantFailure: []string{"something else"},
		},
		"a completed Job has all its operations done": {
			actions: three, tasks: []fixture{{0, taskCompleted}, {1, taskCompleted}, {2, taskCompleted}},
			status: func(s *bmcv2.JobStatus) {
				s.Conditions = append(s.Conditions, bmcv2.Condition{Type: bmcv2.ConditionTypeCompleted, Status: bmcv2.ConditionStatusTrue})
			},
			wantCompleted: 3, wantConditions: []string{"Running=True", "Completed=True"},
		},
		"the Task of the last action alone says the same: the actions before it are done": {
			actions: three, tasks: []fixture{{2, taskStarted}},
			wantCompleted: 2, wantPerformed: true, wantConditions: []string{"Running=True"},
		},
		"the operations that are done only grow": {
			actions: three, tasks: []fixture{{0, taskStarted}},
			status:        func(s *bmcv2.JobStatus) { s.CompletedOperations = 2 },
			wantCompleted: 2, wantConditions: []string{"Running=True"},
		},
		// status is no operation, and an action that sets two fields is two.
		"an action is not an operation: a Task that completed": {
			actions:       []bmc.Action{status, {PowerAction: toPtr(bmc.PowerHardOff), BootDevice: pxeAction().BootDevice}, on},
			tasks:         []fixture{{0, taskCompleted}, {1, taskCompleted}},
			wantCompleted: 2, wantConditions: []string{"Running=True"},
		},
		"an action is not an operation: a Task that started": {
			actions:       []bmc.Action{status, {PowerAction: toPtr(bmc.PowerHardOff), BootDevice: pxeAction().BootDevice}, on},
			tasks:         []fixture{{0, taskCompleted}, {1, taskCompleted}, {2, taskStarted}},
			wantCompleted: 2, wantPerformed: true, wantConditions: []string{"Running=True"},
		},
		"an action without an operation performed nothing": {
			actions: []bmc.Action{off, status, on}, tasks: []fixture{{0, taskCompleted}, {1, taskStarted}},
			wantCompleted: 1, wantConditions: []string{"Running=True"},
		},
		"an action without an operation that failed": {
			actions: []bmc.Action{off, status, on}, tasks: []fixture{{0, taskCompleted}, {1, taskFailed}},
			wantCompleted: 1, wantConditions: []string{"Running=True", "Failed=True"},
			wantFailure: []string{"task test-namespace/job-task-1 failed", "the BMC said no"},
		},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			job := legacyJob(t, tt.actions...)
			if tt.status != nil {
				tt.status(&job.Status)
			}
			objs := []client.Object{job}
			for _, f := range tt.tasks {
				objs = append(objs, taskOf(job, f.index, f.state))
			}
			cl := newClientBuilder().WithObjects(objs...).Build()
			r := controller.NewJobMigrationReconciler(cl, cl)
			r.SetNowFunc(func() time.Time { return now })

			if _, err := r.Reconcile(context.Background(), jobRequest(job)); err != nil {
				t.Fatalf("Reconcile() error = %v", err)
			}

			got := getJob(t, cl, job)
			if got.Status.CompletedOperations != tt.wantCompleted {
				t.Errorf("completedOperations = %d, want %d", got.Status.CompletedOperations, tt.wantCompleted)
			}
			if diff := cmp.Diff(tt.wantConditions, conditionSummary(got.Status.Conditions)); diff != "" {
				t.Errorf("conditions (-want +got):\n%s", diff)
			}
			running := condition(got.Status.Conditions, bmcv2.ConditionTypeRunning)
			if performed := !running.LastUpdateTime.IsZero(); performed != tt.wantPerformed {
				t.Errorf("Running lastUpdateTime = %v, want an operation performed: %v", running.LastUpdateTime, tt.wantPerformed)
			}
			if tt.wantPerformed && !running.LastUpdateTime.Time.Equal(taskStart().Time) {
				t.Errorf("Running lastUpdateTime = %v, want when the Task started, %v", running.LastUpdateTime, taskStart())
			}
			if failed := condition(got.Status.Conditions, bmcv2.ConditionTypeFailed); failed != nil {
				for _, want := range tt.wantFailure {
					if !strings.Contains(failed.Message, want) {
						t.Errorf("Failed message = %q, want it to contain %q", failed.Message, want)
					}
				}
			}
			if !got.Status.StartTime.Equal(job.Status.StartTime) {
				t.Errorf("startTime = %v, want it kept at %v", got.Status.StartTime, job.Status.StartTime)
			}
			if left := listTasks(t, cl); len(left) != 0 {
				t.Errorf("Tasks left: %v, want them deleted", left)
			}

			// Nothing is left to migrate.
			if _, err := r.Reconcile(context.Background(), jobRequest(job)); err != nil {
				t.Fatalf("second Reconcile() error = %v", err)
			}
			if diff := cmp.Diff(got.Status, getJob(t, cl, job).Status); diff != "" {
				t.Errorf("the second reconcile changed the status (-first +second):\n%s", diff)
			}
		})
	}
}

// TestJobMigrationLeavesOtherTasks: only the Tasks a Job controls are its Tasks.
func TestJobMigrationLeavesOtherTasks(t *testing.T) {
	job := legacyJob(t, powerAction(bmc.PowerOn))
	own := taskOf(job, 0, taskCompleted)

	alone := taskOf(job, 0, taskCompleted)
	alone.Name, alone.OwnerReferences = "alone", nil

	batch := taskOf(job, 0, taskCompleted)
	batch.Name = "of-a-batch-job"
	batch.OwnerReferences[0].APIVersion = batchv1.SchemeGroupVersion.String()

	notController := taskOf(job, 0, taskCompleted)
	notController.Name = "not-controlled"
	notController.OwnerReferences[0].Controller = nil

	cl := newClientBuilder().WithObjects(job, own, alone, batch, notController).Build()
	if _, err := controller.NewJobMigrationReconciler(cl, cl).Reconcile(context.Background(), jobRequest(job)); err != nil {
		t.Fatalf("Reconcile() error = %v", err)
	}

	if diff := cmp.Diff([]string{"alone", "not-controlled", "of-a-batch-job"}, listTasks(t, cl)); diff != "" {
		t.Errorf("Tasks left (-want +got):\n%s", diff)
	}
}

// TestJobMigrationOfAJobThatIsGone: the Tasks of a Job that is gone are deleted, as the garbage
// collector does, and a Job of the same name that came after it is not given their progress.
func TestJobMigrationOfAJobThatIsGone(t *testing.T) {
	t.Run("no Job has the name", func(t *testing.T) {
		job := legacyJob(t, powerAction(bmc.PowerOn))
		cl := newClientBuilder().WithObjects(taskOf(job, 0, taskCompleted)).Build()
		if _, err := controller.NewJobMigrationReconciler(cl, cl).Reconcile(context.Background(), jobRequest(job)); err != nil {
			t.Fatalf("Reconcile() error = %v", err)
		}
		if left := listTasks(t, cl); len(left) != 0 {
			t.Errorf("Tasks left: %v, want them deleted", left)
		}
	})

	t.Run("another Job has the name", func(t *testing.T) {
		gone := legacyJob(t, powerAction(bmc.PowerOn))
		job := legacyJob(t, powerAction(bmc.PowerOn))
		job.UID = "another-uid"
		cl := newClientBuilder().WithObjects(job, taskOf(gone, 0, taskCompleted)).Build()
		if _, err := controller.NewJobMigrationReconciler(cl, cl).Reconcile(context.Background(), jobRequest(job)); err != nil {
			t.Fatalf("Reconcile() error = %v", err)
		}
		if left := listTasks(t, cl); len(left) != 0 {
			t.Errorf("Tasks left: %v, want them deleted", left)
		}
		if got := getJob(t, cl, job); got.Status.CompletedOperations != 0 {
			t.Errorf("completedOperations = %d, want 0: the Task was another Job's", got.Status.CompletedOperations)
		}
	})

	t.Run("the Job is being deleted", func(t *testing.T) {
		job := legacyJob(t, powerAction(bmc.PowerOn))
		deleted := metav1.NewTime(taskStart().Time)
		job.DeletionTimestamp, job.Finalizers = &deleted, []string{"example.com/hold"}
		cl := newClientBuilder().WithObjects(job, taskOf(job, 0, taskCompleted)).Build()
		if _, err := controller.NewJobMigrationReconciler(cl, cl).Reconcile(context.Background(), jobRequest(job)); err != nil {
			t.Fatalf("Reconcile() error = %v", err)
		}
		if left := listTasks(t, cl); len(left) != 1 {
			t.Errorf("Tasks left: %v, want the one of the Job, which goes with it", left)
		}
	})
}

// TestJobMigrationKeepsTheTasksUntilTheStatusIsWritten: a Task that is deleted before the status has
// what it said is progress that is lost.
func TestJobMigrationKeepsTheTasksUntilTheStatusIsWritten(t *testing.T) {
	job := legacyJob(t, powerAction(bmc.PowerHardOff), powerAction(bmc.PowerOn))
	conflict := apierrors.NewConflict(schema.GroupResource{Group: bmcv2.GroupVersion.Group, Resource: "jobs"}, job.Name, errors.New("the Job changed"))
	var lock string
	cl := newClientBuilder().
		WithObjects(job, taskOf(job, 0, taskCompleted), taskOf(job, 1, taskStarted)).
		WithInterceptorFuncs(interceptor.Funcs{
			SubResourcePatch: func(_ context.Context, _ client.Client, _ string, obj client.Object, patch client.Patch, _ ...client.SubResourcePatchOption) error {
				data, err := patch.Data(obj)
				if err != nil {
					return err
				}
				lock = string(data)
				return conflict
			},
		}).Build()

	_, err := controller.NewJobMigrationReconciler(cl, cl).Reconcile(context.Background(), jobRequest(job))
	if !apierrors.IsConflict(err) {
		t.Fatalf("Reconcile() error = %v, want the conflict", err)
	}
	if left := listTasks(t, cl); len(left) != 2 {
		t.Errorf("Tasks left: %v, want both", left)
	}
	// The patch only applies to the Job as it was read.
	if !strings.Contains(lock, `"resourceVersion"`) {
		t.Errorf("the status patch %s does not name the resourceVersion of the Job it was made for", lock)
	}
}

// TestJobMigrationDeletesTheTasksAsTheyWereRead: a Task that changed after it was read is not deleted
// with what it said then, and the Task of the last action, which says how far the Job got, goes last.
func TestJobMigrationDeletesTheTasksAsTheyWereRead(t *testing.T) {
	job := legacyJob(t, powerAction(bmc.PowerHardOff), pxeAction(), powerAction(bmc.PowerOn))
	type deletion struct {
		name          string
		preconditions bool
	}
	var deleted []deletion
	stray := taskOf(job, 0, taskCompleted)
	stray.Name = "job-task-other"
	cl := newClientBuilder().
		WithObjects(job, taskOf(job, 2, taskStarted), stray, taskOf(job, 0, taskCompleted), taskOf(job, 1, taskCompleted)).
		WithInterceptorFuncs(interceptor.Funcs{
			Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
				o := &client.DeleteOptions{}
				o.ApplyOptions(opts)
				p := o.Preconditions
				deleted = append(deleted, deletion{obj.GetName(), p != nil && p.UID != nil && *p.UID == obj.GetUID() && p.ResourceVersion != nil && *p.ResourceVersion == obj.GetResourceVersion() && obj.GetResourceVersion() != ""})
				return c.Delete(ctx, obj, opts...)
			},
		}).Build()

	if _, err := controller.NewJobMigrationReconciler(cl, cl).Reconcile(context.Background(), jobRequest(job)); err != nil {
		t.Fatalf("Reconcile() error = %v", err)
	}

	want := []deletion{{"job-task-other", true}, {"job-task-0", true}, {"job-task-1", true}, {"job-task-2", true}}
	if diff := cmp.Diff(want, deleted, cmp.AllowUnexported(deletion{})); diff != "" {
		t.Errorf("deletions (-want +got):\n%s", diff)
	}
}

// TestJobWaitsForItsTasks takes a Job a v1alpha1 Job controller left in the middle through the
// upgrade: nothing runs it, or its Tasks, before its Tasks are in its status, and then it goes on
// where they say it was.
func TestJobWaitsForItsTasks(t *testing.T) {
	tests := map[string]struct {
		last      string
		wantCalls []string
	}{
		// The power off was performed: it is only waited for.
		"the operation the Job is at was performed":     {last: taskStarted, wantCalls: []string{"PowerStateGet", "BootDeviceSet(pxe, persistent=false, efi=true)"}},
		"the operation the Job is at was not performed": {last: taskNotStarted, wantCalls: []string{"PowerSet(off)", "PowerStateGet", "BootDeviceSet(pxe, persistent=false, efi=true)"}},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			job := legacyJob(t, powerAction(bmc.PowerOn), powerAction(bmc.PowerHardOff), pxeAction())
			cl := newClientBuilder().
				WithObjects(job, createMachine(), createSecret(), taskOf(job, 0, taskCompleted), taskOf(job, 1, tt.last)).
				Build()
			provider := &testProvider{Powerstate: "off", PowerSetOK: true, BootdeviceOK: true}
			jobs := controller.NewJobReconciler(cl, cl, newTestClient(provider))
			jobs.SetNowFunc(func() time.Time { return taskStart().Add(time.Minute) })
			tasks := controller.NewTaskReconciler(cl, newTestClient(provider))

			// Before the migration: the Job waits, and its Tasks are not run.
			if _, err := jobs.Reconcile(context.Background(), jobRequest(job)); err != nil {
				t.Fatalf("Job Reconcile() error = %v", err)
			}
			for i := range 2 {
				key := types.NamespacedName{Namespace: job.Namespace, Name: taskOf(job, i, "").Name}
				if _, err := tasks.Reconcile(context.Background(), reconcile.Request{NamespacedName: key}); err != nil {
					t.Fatalf("Task Reconcile() error = %v", err)
				}
			}
			if calls, opens := provider.recorded(); len(calls) != 0 || opens != 0 {
				t.Fatalf("before the migration: BMC calls %v in %d sessions, want none", calls, opens)
			}
			if got := getJob(t, cl, job); got.Status.CompletedOperations != 0 {
				t.Fatalf("before the migration: completedOperations = %d, want 0", got.Status.CompletedOperations)
			}

			if _, err := controller.NewJobMigrationReconciler(cl, cl).Reconcile(context.Background(), jobRequest(job)); err != nil {
				t.Fatalf("migration Reconcile() error = %v", err)
			}

			// After it: the Job goes on with the operation its Tasks said it was at.
			if _, err := jobs.Reconcile(context.Background(), jobRequest(job)); err != nil {
				t.Fatalf("Job Reconcile() error = %v", err)
			}
			if diff := cmp.Diff(tt.wantCalls, mustCalls(provider)); diff != "" {
				t.Errorf("BMC calls (-want +got):\n%s", diff)
			}
			got := getJob(t, cl, job)
			if got.Status.CompletedOperations != 3 || !bmcv2.HasConditionStatus(got.Status.Conditions, bmcv2.ConditionTypeCompleted, bmcv2.ConditionStatusTrue) {
				t.Errorf("status = %+v, want 3 completed operations and Completed", got.Status)
			}
		})
	}
}

// TestJobWithoutTheTaskKind: where the bmc Task CRD is not installed there are no Tasks to wait for,
// and none to list.
func TestJobWithoutTheTaskKind(t *testing.T) {
	job := newJob(powerOp(bmcv2.PowerOperationOn))
	job.Spec.Connection = newConnection("10.0.0.1")
	listed := false
	cl := newClientBuilder().WithObjects(job, createSecret()).WithInterceptorFuncs(interceptor.Funcs{
		List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
			if _, ok := list.(*bmc.TaskList); ok {
				listed = true
			}
			return c.List(ctx, list, opts...)
		},
	}).Build()
	r := controller.NewJobReconciler(cl, cl, newTestClient(&testProvider{Powerstate: "on", PowerSetOK: true}))
	r.SetTasks(false)

	if _, err := r.Reconcile(context.Background(), jobRequest(job)); err != nil {
		t.Fatalf("Reconcile() error = %v", err)
	}
	if listed {
		t.Error("the Tasks were listed")
	}
	if got := getJob(t, cl, job); !bmcv2.HasConditionStatus(got.Status.Conditions, bmcv2.ConditionTypeCompleted, bmcv2.ConditionStatusTrue) {
		t.Errorf("status = %+v, want Completed", got.Status)
	}
}
