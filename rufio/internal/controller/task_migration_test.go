package controller_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"
	"github.com/tinkerbell/tinkerbell/api/conversion"
	"github.com/tinkerbell/tinkerbell/api/v1alpha1/bmc"
	bmcv2 "github.com/tinkerbell/tinkerbell/api/v1alpha2/tinkerbell/bmc"
	"github.com/tinkerbell/tinkerbell/rufio/internal/controller"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/tools/events"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

// aloneTask is a bmc Task somebody created to run one action, in state (see taskOf).
func aloneTask(action bmc.Action, state string) *bmc.Task {
	task := taskOf(&bmcv2.Job{ObjectMeta: metav1.ObjectMeta{Namespace: "test-namespace", Name: "unused"}}, 0, state)
	task.Name, task.UID = "alone", "task-uid"
	task.Labels, task.OwnerReferences = map[string]string{"team": "metal"}, nil
	task.Spec = bmc.TaskSpec{Task: action, Connection: createMachine().Spec.Connection}
	return task
}

func taskRequest(task *bmc.Task) reconcile.Request {
	return reconcile.Request{NamespacedName: client.ObjectKeyFromObject(task)}
}

func newTaskMigration(c client.Client) (*controller.TaskMigrationReconciler, *events.FakeRecorder) {
	recorder := events.NewFakeRecorder(8)
	r := controller.NewTaskMigrationReconciler(c, c, recorder)
	r.SetNowFunc(migrationNow)
	return r, recorder
}

// jobOfTask returns the Job of the name of task, or nil.
func jobOfTask(t *testing.T, c client.Client, task *bmc.Task) *bmcv2.Job {
	t.Helper()
	job := &bmcv2.Job{}
	if err := c.Get(context.Background(), client.ObjectKeyFromObject(task), job); err != nil {
		if apierrors.IsNotFound(err) {
			return nil
		}
		t.Fatal(err)
	}
	return job
}

// TestTaskMigration: a Task of its own that ended is replaced by a Job that says how it ended.
func TestTaskMigration(t *testing.T) {
	ctx := context.Background()
	end := metav1.NewTime(taskStart().Add(1e9))
	start := taskStart()

	t.Run("completed", func(t *testing.T) {
		task := aloneTask(powerAction(bmc.PowerHardOff), taskCompleted)
		cl := newClientBuilder().WithObjects(task, createSecret()).Build()
		r, recorder := newTaskMigration(cl)

		if _, err := r.Reconcile(ctx, taskRequest(task)); err != nil {
			t.Fatalf("Reconcile() error = %v", err)
		}
		if left := listTasks(t, cl); len(left) != 0 {
			t.Errorf("Tasks left: %v, want none", left)
		}
		job := jobOfTask(t, cl, task)
		if job == nil {
			t.Fatal("no Job has the name of the Task")
		}
		conn := &bmcv2.Connection{}
		if err := bmc.Convert_v1alpha1_Task_To_v1alpha2_Connection(task, conn, nil); err != nil {
			t.Fatal(err)
		}
		wantSpec := bmcv2.JobSpec{Connection: conn, Operations: []bmcv2.Operation{powerOp(bmcv2.PowerOperationOff)}}
		if diff := cmp.Diff(wantSpec, job.Spec); diff != "" {
			t.Errorf("Job spec (-want +got):\n%s", diff)
		}
		if job.Annotations[controller.AnnotationTask] != "task-uid" || job.Labels["team"] != "metal" {
			t.Errorf("Job annotations %v and labels %v, want the UID of the Task and its labels", job.Annotations, job.Labels)
		}
		wantStatus := bmcv2.JobStatus{
			StartTime: &start, CompletionTime: &end, CompletedOperations: 1,
			Conditions: []bmcv2.Condition{
				{Type: bmcv2.ConditionTypeRunning, Status: bmcv2.ConditionStatusTrue, LastUpdateTime: end},
				{Type: bmcv2.ConditionTypeCompleted, Status: bmcv2.ConditionStatusTrue, LastUpdateTime: end},
			},
		}
		if diff := cmp.Diff(wantStatus, job.Status, cmp.Comparer(func(a, b metav1.Time) bool { return a.Equal(&b) })); diff != "" {
			t.Errorf("Job status (-want +got):\n%s", diff)
		}
		if len(recorder.Events) != 0 {
			t.Errorf("event %q, want none", <-recorder.Events)
		}

		// The Job is a record. The Job controller never runs it: the Task ran the action.
		provider := &testProvider{Powerstate: "on", PowerSetOK: true}
		if _, err := controller.NewJobReconciler(cl, cl, newTestClient(provider)).Reconcile(ctx, jobRequest(job)); err != nil {
			t.Fatalf("Job Reconcile() error = %v", err)
		}
		if calls, opens := provider.recorded(); len(calls) != 0 || opens != 0 {
			t.Errorf("BMC calls %v in %d sessions for the Job of a Task, want none", calls, opens)
		}
	})

	t.Run("failed", func(t *testing.T) {
		task := aloneTask(pxeAction(), taskFailed)
		cl := newClientBuilder().WithObjects(task).Build()
		r, _ := newTaskMigration(cl)

		if _, err := r.Reconcile(ctx, taskRequest(task)); err != nil {
			t.Fatalf("Reconcile() error = %v", err)
		}
		job := jobOfTask(t, cl, task)
		if job == nil || len(listTasks(t, cl)) != 0 {
			t.Fatalf("Job = %v, Tasks left %v; want the Job and no Task", job, listTasks(t, cl))
		}
		failed := condition(job.Status.Conditions, bmcv2.ConditionTypeFailed)
		if failed == nil || failed.Status != bmcv2.ConditionStatusTrue || failed.Message != "the BMC said no" {
			t.Errorf("Failed condition = %+v, want what the Task said", failed)
		}
		if job.Status.CompletedOperations != 0 || job.Status.CompletionTime != nil || !job.Status.StartTime.Equal(&start) {
			t.Errorf("status = %+v, want no completed operation, no completion time, and the start time of the Task", job.Status)
		}
		if bmcv2.HasConditionStatus(job.Status.Conditions, bmcv2.ConditionTypeCompleted, bmcv2.ConditionStatusTrue) {
			t.Error("the Job of a Task that failed is Completed")
		}
	})

	// The Task of a Job is one that could be replaced, were it on its own: the JobMigrationReconciler
	// moves it into its Job.
	ofAJob := aloneTask(powerAction(bmc.PowerOn), taskCompleted)
	ofAJob.OwnerReferences = taskOf(legacyJob(t, powerAction(bmc.PowerOn)), 0, taskCompleted).OwnerReferences
	for name, task := range map[string]*bmc.Task{
		"not started": aloneTask(powerAction(bmc.PowerOn), taskNotStarted),
		"running":     aloneTask(powerAction(bmc.PowerOn), taskStarted),
		"of a Job":    ofAJob,
	} {
		t.Run(name+" is left alone", func(t *testing.T) {
			cl := newClientBuilder().WithObjects(task).Build()
			r, recorder := newTaskMigration(cl)
			if result, err := r.Reconcile(ctx, taskRequest(task)); err != nil || !result.IsZero() {
				t.Fatalf("Reconcile() = %+v, %v; want nothing", result, err)
			}
			left := listTasks(t, cl)
			if len(left) != 1 {
				t.Fatalf("Tasks left: %v, want the Task", left)
			}
			// Left alone, and not kept for a reason: nothing is wrong with it.
			got := &bmc.Task{}
			if err := cl.Get(ctx, client.ObjectKeyFromObject(task), got); err != nil {
				t.Fatal(err)
			}
			if reason, ok := got.Annotations[conversion.AnnotationTranslation]; ok || len(recorder.Events) != 0 {
				t.Errorf("reason %q, %d events; want neither", reason, len(recorder.Events))
			}
			jobs := &bmcv2.JobList{}
			if err := cl.List(ctx, jobs); err != nil {
				t.Fatal(err)
			}
			if len(jobs.Items) != 0 {
				t.Errorf("%d Jobs were created, want none", len(jobs.Items))
			}
		})
	}
}

// TestTaskMigrationKeepsTheTaskUntilTheJobSaysHowItEnded: a Task that is deleted before the status of
// its Job is written is an outcome that is lost, and a Job without that status must not be run.
func TestTaskMigrationKeepsTheTaskUntilTheJobSaysHowItEnded(t *testing.T) {
	ctx := context.Background()
	task := aloneTask(powerAction(bmc.PowerHardOff), taskCompleted)
	fail := true
	cl := newClientBuilder().WithObjects(task, createSecret()).WithInterceptorFuncs(interceptor.Funcs{
		SubResourcePatch: func(ctx context.Context, c client.Client, sub string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
			if fail {
				return errors.New("the API server is away")
			}
			return c.SubResource(sub).Patch(ctx, obj, patch, opts...)
		},
	}).Build()
	r, _ := newTaskMigration(cl)

	if _, err := r.Reconcile(ctx, taskRequest(task)); err == nil {
		t.Fatal("Reconcile() error = nil, want the status that was not written")
	}
	if left := listTasks(t, cl); len(left) != 1 {
		t.Fatalf("Tasks left: %v, want the Task", left)
	}
	job := jobOfTask(t, cl, task)
	if job == nil {
		t.Fatal("the Job was not created")
	}
	provider := &testProvider{Powerstate: "on", PowerSetOK: true}
	jobs := controller.NewJobReconciler(cl, cl, newTestClient(provider))
	if _, err := jobs.Reconcile(ctx, jobRequest(job)); err != nil {
		t.Fatalf("Job Reconcile() error = %v", err)
	}
	if calls, opens := provider.recorded(); len(calls) != 0 || opens != 0 {
		t.Fatalf("BMC calls %v in %d sessions for a Job that waits for its Task, want none: the Task ran the action", calls, opens)
	}

	// The next attempt finds the Job it created, and finishes.
	fail = false
	if _, err := r.Reconcile(ctx, taskRequest(task)); err != nil {
		t.Fatalf("Reconcile() error = %v", err)
	}
	if left := listTasks(t, cl); len(left) != 0 {
		t.Errorf("Tasks left: %v, want none", left)
	}
	if got := jobOfTask(t, cl, task); got == nil || !bmcv2.HasConditionStatus(got.Status.Conditions, bmcv2.ConditionTypeCompleted, bmcv2.ConditionStatusTrue) {
		t.Errorf("Job = %+v, want Completed", got)
	}
}

// TestTaskMigrationAndTheJobOfItsName covers the Jobs that already have the name of the Task.
func TestTaskMigrationAndTheJobOfItsName(t *testing.T) {
	ctx := context.Background()
	jobNamed := func(task *bmc.Task, annotation string) *bmcv2.Job {
		job := newJob(powerOp(bmcv2.PowerOperationOn))
		job.Name, job.Namespace = task.Name, task.Namespace
		job.Spec.Connection = newConnection("10.0.0.1")
		if annotation != "" {
			job.Annotations = map[string]string{controller.AnnotationTask: annotation}
		}
		return job
	}

	t.Run("somebody's Job", func(t *testing.T) {
		task := aloneTask(powerAction(bmc.PowerHardOff), taskCompleted)
		theirs := jobNamed(task, "")
		cl := newClientBuilder().WithObjects(task, theirs).Build()
		r, recorder := newTaskMigration(cl)

		for range 2 {
			if _, err := r.Reconcile(ctx, taskRequest(task)); err != nil {
				t.Fatalf("Reconcile() error = %v", err)
			}
		}
		got := &bmc.Task{}
		if err := cl.Get(ctx, client.ObjectKeyFromObject(task), got); err != nil {
			t.Fatalf("the Task: %v", err)
		}
		reason := got.Annotations[conversion.AnnotationTranslation]
		if !strings.HasPrefix(reason, "not replaced by a v1alpha2 Job: ") || !strings.Contains(reason, `job "alone" already exists`) {
			t.Errorf("annotation %s = %q, want why the Task was not replaced", conversion.AnnotationTranslation, reason)
		}
		if diff := cmp.Diff(theirs.Spec, jobOfTask(t, cl, task).Spec); diff != "" {
			t.Errorf("their Job (-before +after):\n%s", diff)
		}
		if len(jobOfTask(t, cl, task).Status.Conditions) != 0 {
			t.Error("their Job got the status of the Task")
		}
		if len(recorder.Events) != 1 {
			t.Errorf("%d events, want one for a reason that did not change", len(recorder.Events))
		}
	})

	t.Run("the Job of an earlier Task of the name", func(t *testing.T) {
		task := aloneTask(powerAction(bmc.PowerHardOff), taskCompleted)
		earlier := jobNamed(task, "an-earlier-uid")
		earlier.Status.Conditions = []bmcv2.Condition{{Type: bmcv2.ConditionTypeFailed, Status: bmcv2.ConditionStatusTrue, Message: "earlier"}}
		cl := newClientBuilder().WithObjects(task, earlier).Build()
		r, _ := newTaskMigration(cl)

		// Its Job goes first, and its deletion reconciles the Task again.
		if _, err := r.Reconcile(ctx, taskRequest(task)); err != nil {
			t.Fatalf("Reconcile() error = %v", err)
		}
		if jobOfTask(t, cl, task) != nil || len(listTasks(t, cl)) != 1 {
			t.Fatalf("after the first reconcile: Job = %v, Tasks %v; want the earlier Job gone and the Task there", jobOfTask(t, cl, task), listTasks(t, cl))
		}
		if _, err := r.Reconcile(ctx, taskRequest(task)); err != nil {
			t.Fatalf("Reconcile() error = %v", err)
		}
		job := jobOfTask(t, cl, task)
		if job == nil || job.Annotations[controller.AnnotationTask] != "task-uid" || !bmcv2.HasConditionStatus(job.Status.Conditions, bmcv2.ConditionTypeCompleted, bmcv2.ConditionStatusTrue) {
			t.Errorf("Job = %+v, want the Job of this Task, Completed", job)
		}
		if left := listTasks(t, cl); len(left) != 0 {
			t.Errorf("Tasks left: %v, want none", left)
		}
	})

	t.Run("a Job that waits for a Task that is gone", func(t *testing.T) {
		task := aloneTask(powerAction(bmc.PowerHardOff), taskCompleted)
		cl := newClientBuilder().WithObjects(jobNamed(task, "task-uid")).Build()
		r, _ := newTaskMigration(cl)
		if _, err := r.Reconcile(ctx, taskRequest(task)); err != nil {
			t.Fatalf("Reconcile() error = %v", err)
		}
		if job := jobOfTask(t, cl, task); job != nil {
			t.Error("the Job is still there: it says nothing, and is never run")
		}
	})

	t.Run("Jobs that are not waiting stay when no Task has their name", func(t *testing.T) {
		task := aloneTask(powerAction(bmc.PowerHardOff), taskCompleted)
		for name, job := range map[string]*bmcv2.Job{"somebody's": jobNamed(task, ""), "one that says how its Task ended": jobNamed(task, "task-uid")} {
			if job.Annotations != nil {
				job.Status.Conditions = []bmcv2.Condition{{Type: bmcv2.ConditionTypeCompleted, Status: bmcv2.ConditionStatusTrue}}
			}
			cl := newClientBuilder().WithObjects(job).Build()
			r, _ := newTaskMigration(cl)
			if _, err := r.Reconcile(ctx, taskRequest(task)); err != nil {
				t.Fatalf("%s: Reconcile() error = %v", name, err)
			}
			if jobOfTask(t, cl, task) == nil {
				t.Errorf("%s: the Job was deleted", name)
			}
		}
	})
}

// TestTaskMigrationKeepsATaskItCannotReplace: what has no v1alpha2 form stays where it is.
func TestTaskMigrationKeepsATaskItCannotReplace(t *testing.T) {
	elsewhere := aloneTask(powerAction(bmc.PowerOn), taskCompleted)
	elsewhere.Spec.Connection.AuthSecretRef.Namespace = "elsewhere"
	tests := map[string]struct {
		task *bmc.Task
		want string
	}{
		"an action without an operation":       {task: aloneTask(powerAction(bmc.PowerStatus), taskCompleted), want: "its action has no v1alpha2 operation"},
		"a connection without a v1alpha2 form": {task: elsewhere, want: "its connection has no v1alpha2 form"},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			cl := newClientBuilder().WithObjects(tt.task).Build()
			r, recorder := newTaskMigration(cl)
			if _, err := r.Reconcile(ctx, taskRequest(tt.task)); err != nil {
				t.Fatalf("Reconcile() error = %v", err)
			}
			got := &bmc.Task{}
			if err := cl.Get(ctx, client.ObjectKeyFromObject(tt.task), got); err != nil {
				t.Fatalf("the Task: %v", err)
			}
			if reason := got.Annotations[conversion.AnnotationTranslation]; !strings.Contains(reason, tt.want) {
				t.Errorf("annotation %s = %q, want %q", conversion.AnnotationTranslation, reason, tt.want)
			}
			if jobOfTask(t, cl, tt.task) != nil {
				t.Error("a Job was created")
			}
			if len(recorder.Events) != 1 {
				t.Errorf("%d events, want one", len(recorder.Events))
			}
		})
	}
}

// TestTaskMigrationDeletesTheTaskAsItWasRead: a Task that changed since is read again.
func TestTaskMigrationDeletesTheTaskAsItWasRead(t *testing.T) {
	task := aloneTask(powerAction(bmc.PowerHardOff), taskCompleted)
	var got *client.DeleteOptions
	var read client.Object
	cl := newClientBuilder().WithObjects(task).WithInterceptorFuncs(interceptor.Funcs{
		Delete: func(_ context.Context, _ client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
			got = &client.DeleteOptions{}
			got.ApplyOptions(opts)
			read = obj
			return apierrors.NewConflict(schema.GroupResource{Group: bmc.GroupVersion.Group, Resource: "tasks"}, obj.GetName(), errors.New("the Task changed"))
		},
	}).Build()
	r, _ := newTaskMigration(cl)

	result, err := r.Reconcile(context.Background(), taskRequest(task))
	if err != nil || result.RequeueAfter <= 0 {
		t.Fatalf("Reconcile() = %+v, %v; want another attempt and no error", result, err)
	}
	if got == nil {
		t.Fatal("no delete was attempted")
	}
	p := got.Preconditions
	if p == nil || p.UID == nil || *p.UID != read.GetUID() || p.ResourceVersion == nil || *p.ResourceVersion != read.GetResourceVersion() || read.GetResourceVersion() == "" {
		t.Errorf("preconditions = %+v, want the UID and the resourceVersion of the Task as it was read", p)
	}
}

// TestTaskOperations: the Job of a Task has the operation the Task controller ran for its action.
func TestTaskOperations(t *testing.T) {
	bios := bootPXEOp()
	bios.BootDevice.Override, bios.BootDevice.Mode = "", bmcv2.BootDeviceModeBIOS
	uefi := bootPXEOp()
	uefi.BootDevice.Override = ""
	on := bmc.PowerOn
	tests := map[string]struct {
		action bmc.Action
		want   []bmcv2.Operation
	}{
		"a power action":                          {action: powerAction(bmc.PowerOn), want: []bmcv2.Operation{powerOp(bmcv2.PowerOperationOn)}},
		"a power status":                          {action: powerAction(bmc.PowerStatus)},
		"nothing":                                 {},
		"a boot device, not EFI":                  {action: bmc.Action{BootDevice: &bmc.BootDeviceConfig{Device: bmc.PXE}}, want: []bmcv2.Operation{bios}},
		"a one time boot device":                  {action: bmc.Action{OneTimeBootDeviceAction: &bmc.OneTimeBootDeviceAction{Devices: []bmc.BootDevice{bmc.PXE}, EFIBoot: true}}, want: []bmcv2.Operation{uefi}},
		"a one time boot device without a device": {action: bmc.Action{OneTimeBootDeviceAction: &bmc.OneTimeBootDeviceAction{}}},
		// The Task controller runs the power action of an action that sets both, and only that.
		"a power action and a one time boot device": {
			action: bmc.Action{PowerAction: &on, OneTimeBootDeviceAction: &bmc.OneTimeBootDeviceAction{Devices: []bmc.BootDevice{bmc.PXE}}},
			want:   []bmcv2.Operation{powerOp(bmcv2.PowerOperationOn)},
		},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			if diff := cmp.Diff(tt.want, controller.TaskOperations(tt.action)); diff != "" {
				t.Errorf("operations (-want +got):\n%s", diff)
			}
		})
	}
}
