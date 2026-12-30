package controller

import (
	"context"
	"fmt"
	"maps"
	"time"

	"github.com/go-logr/logr"
	bmcv1 "github.com/tinkerbell/tinkerbell/api/v1alpha1/bmc"
	"github.com/tinkerbell/tinkerbell/api/v1alpha2/tinkerbell/bmc"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	ctrlcontroller "sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
)

// AnnotationTask is set on a Job that replaced a bmc Task somebody created to run a single action, to
// the UID of that Task. The Job has the name of the Task, its connection and the operation its action
// is, and its status says how the Task ended.
//
// The Job is not run: the Task ran the action. Until its status says how the Task ended, the
// JobReconciler leaves it alone.
const AnnotationTask = "bmc.tinkerbell.org/v1alpha1-task"

// TaskMigrationReconciler replaces the bmc Tasks that no Job controls with Jobs.
//
// v1alpha2 has no bmc Task. A Task that somebody created to run one action against a BMC is, in
// v1alpha2, a Job with a connection of its own and one operation. Such a Task is still run by the
// TaskReconciler. Once it completed or failed this controller:
//
//   - creates a Job of its name with its connection and the operation that its action is, annotated
//     AnnotationTask so that it is not run;
//   - writes to the status of the Job how the Task ended, and when;
//   - deletes the Task.
//
// A Task that cannot be replaced stays, with the reason in its conversion.AnnotationTranslation
// annotation and in a Warning event. The Tasks of a Job are not its business: the
// JobMigrationReconciler moves those into their Job.
type TaskMigrationReconciler struct {
	client client.Client
	// reader reads Jobs from the API server rather than the cache: the Job this controller just created
	// must not be taken for one that is missing, nor one whose status it just wrote for one without.
	reader   client.Reader
	recorder events.EventRecorder
	nowFunc  func() time.Time
}

// NewTaskMigrationReconciler returns a new TaskMigrationReconciler. reader is used to read the Jobs;
// it should not be a cache.
func NewTaskMigrationReconciler(c client.Client, reader client.Reader, recorder events.EventRecorder) *TaskMigrationReconciler {
	return &TaskMigrationReconciler{client: c, reader: reader, recorder: recorder, nowFunc: time.Now}
}

//+kubebuilder:rbac:groups=bmc.tinkerbell.org,resources=tasks,verbs=get;list;watch;patch;delete
//+kubebuilder:rbac:groups=bmc.tinkerbell.org,resources=jobs,verbs=get;list;watch;create;delete
//+kubebuilder:rbac:groups=bmc.tinkerbell.org,resources=jobs/status,verbs=get;patch
//+kubebuilder:rbac:groups=events.k8s.io,resources=events,verbs=create;patch;update

// Reconcile replaces a bmc Task that ended with a Job, and deletes it.
func (r *TaskMigrationReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	logger := ctrl.LoggerFrom(ctx).WithName("controllers/TaskMigration").WithValues("task", req.NamespacedName)

	task := &bmcv1.Task{}
	if err := r.client.Get(ctx, req.NamespacedName, task); err != nil {
		if !apierrors.IsNotFound(err) {
			return ctrl.Result{}, fmt.Errorf("failed to get Task %s: %w", req.NamespacedName, err)
		}
		return ctrl.Result{}, r.releaseJob(ctx, logger, req)
	}
	if !task.DeletionTimestamp.IsZero() || jobReference(task) != nil {
		return ctrl.Result{}, nil
	}
	completed := task.HasCondition(bmcv1.TaskCompleted, bmcv1.ConditionTrue)
	failed := task.HasCondition(bmcv1.TaskFailed, bmcv1.ConditionTrue)
	if !completed && !failed {
		// The TaskReconciler runs it, and each change of its status reconciles it here.
		return ctrl.Result{}, nil
	}

	want, err := taskJob(task)
	if err != nil {
		// Nothing changes until the Task does.
		return ctrl.Result{}, r.keep(ctx, logger, task, err.Error())
	}

	job := &bmc.Job{}
	switch err := r.reader.Get(ctx, req.NamespacedName, job); {
	case apierrors.IsNotFound(err):
		job = want
		if err := r.client.Create(ctx, job); err != nil {
			return ctrl.Result{}, fmt.Errorf("failed to create the Job that replaces Task %s: %w", req.NamespacedName, err)
		}
	case err != nil:
		return ctrl.Result{}, fmt.Errorf("failed to get Job %s: %w", req.NamespacedName, err)
	case job.Annotations[AnnotationTask] == "":
		return ctrl.Result{}, r.keep(ctx, logger, task, fmt.Sprintf("job %q already exists and did not replace this task; delete the job or the task", job.Name))
	case job.Annotations[AnnotationTask] != string(task.UID):
		// The Job of a Task of this name that is gone: this Task was created after it.
		if err := r.deleteJob(ctx, job); err != nil {
			return ctrl.Result{}, err
		}
		// Its deletion reconciles the Task again.
		logger.Info("deleted the Job that replaced an earlier bmc Task of this name")
		return ctrl.Result{}, nil
	}

	before := job.DeepCopy()
	r.record(job, task)
	if !equality.Semantic.DeepEqual(before.Status, job.Status) {
		if err := r.client.Status().Patch(ctx, job, client.MergeFromWithOptions(before, client.MergeFromWithOptimisticLock{})); err != nil {
			return ctrl.Result{}, fmt.Errorf("failed to patch Job %s/%s status: %w", job.Namespace, job.Name, err)
		}
	}

	// Only now: a Task that is deleted before the status is written is an outcome that is lost.
	if err := deleteTask(ctx, r.client, task); err != nil {
		if apierrors.IsConflict(err) {
			logger.V(1).Info("the bmc Task changed while it was being deleted, trying again")
			return ctrl.Result{RequeueAfter: time.Second}, nil
		}
		return ctrl.Result{}, err
	}
	logger.Info("replaced the bmc Task with a Job that says how it ended, and deleted it", "completed", completed)

	return ctrl.Result{}, nil
}

// taskJob returns the Job that replaces task: its connection, and the operation its action is.
func taskJob(task *bmcv1.Task) (*bmc.Job, error) {
	conn := &bmc.Connection{}
	if err := bmcv1.Convert_v1alpha1_Task_To_v1alpha2_Connection(task, conn, nil); err != nil {
		return nil, fmt.Errorf("its connection has no v1alpha2 form: %w", err)
	}
	ops := taskOperations(task.Spec.Task)
	if len(ops) == 0 {
		return nil, fmt.Errorf("its action has no v1alpha2 operation; delete the task")
	}
	return &bmc.Job{
		ObjectMeta: metav1.ObjectMeta{
			Namespace:   task.Namespace,
			Name:        task.Name,
			Labels:      maps.Clone(task.Labels),
			Annotations: map[string]string{AnnotationTask: string(task.UID)},
		},
		Spec: bmc.JobSpec{Connection: conn, Operations: ops},
	}, nil
}

// taskOperations returns the operations that the action of a Task is: what the TaskReconciler runs
// for it (see TaskReconciler.runTask), which is one operation or, for an action v1alpha2 has no
// operation for, none.
func taskOperations(a bmcv1.Action) []bmc.Operation {
	if a.PowerAction == nil && a.OneTimeBootDeviceAction != nil { //nolint:staticcheck // deprecated, and still supported.
		return bmcv1.ActionsToV1Alpha2Operations([]bmcv1.Action{{OneTimeBootDeviceAction: a.OneTimeBootDeviceAction}}) //nolint:staticcheck // deprecated, and still supported.
	}
	op := actionOperation(a)
	if equality.Semantic.DeepEqual(op, bmc.Operation{}) {
		return nil
	}
	return []bmc.Operation{op}
}

// record writes how task ended to the status of job, in the terms of the JobReconciler.
func (r *TaskMigrationReconciler) record(job *bmc.Job, task *bmcv1.Task) {
	if bmc.HasConditionStatus(job.Status.Conditions, bmc.ConditionTypeCompleted, bmc.ConditionStatusTrue) ||
		bmc.HasConditionStatus(job.Status.Conditions, bmc.ConditionTypeFailed, bmc.ConditionStatusTrue) {
		return
	}
	at := metav1.NewTime(r.nowFunc())
	if task.Status.CompletionTime != nil {
		at = *task.Status.CompletionTime
	}
	set := func(t bmc.ConditionType, message string) {
		job.Status.Conditions = bmc.SetCondition(job.Status.Conditions, bmc.Condition{
			Type: t, Status: bmc.ConditionStatusTrue, Message: message, LastUpdateTime: at, ObservedGeneration: job.Generation,
		})
	}
	job.Status.StartTime = task.Status.StartTime
	if task.HasCondition(bmcv1.TaskCompleted, bmcv1.ConditionTrue) {
		// Like a Job that ran: it keeps its Running condition.
		set(bmc.ConditionTypeRunning, "")
		set(bmc.ConditionTypeCompleted, "")
		job.Status.CompletionTime = &at
		job.Status.CompletedOperations = int32(len(job.Spec.Operations)) //nolint:gosec // bounded by the number of operations.
		return
	}
	reason := "the Task recorded no reason"
	for _, c := range task.Status.Conditions {
		if c.Type == bmcv1.TaskFailed && c.Status == bmcv1.ConditionTrue && c.Message != "" {
			reason = c.Message
		}
	}
	set(bmc.ConditionTypeFailed, reason)
}

// releaseJob deletes the Job that was created for a Task that is gone before its status said how the
// Task ended: it says nothing, and would never be run.
func (r *TaskMigrationReconciler) releaseJob(ctx context.Context, logger logr.Logger, req ctrl.Request) error {
	job := &bmc.Job{}
	if err := r.reader.Get(ctx, req.NamespacedName, job); err != nil {
		if apierrors.IsNotFound(err) {
			return nil
		}
		return fmt.Errorf("failed to get Job %s: %w", req.NamespacedName, err)
	}
	if !awaitsTask(job) {
		return nil
	}
	if err := r.deleteJob(ctx, job); err != nil {
		return err
	}
	logger.Info("deleted the Job of a bmc Task that is gone before the Job said how it ended")
	return nil
}

// awaitsTask reports whether job replaced a bmc Task and does not say yet how the Task ended. Such a
// Job is not run.
func awaitsTask(job *bmc.Job) bool {
	return job.Annotations[AnnotationTask] != "" &&
		!bmc.HasConditionStatus(job.Status.Conditions, bmc.ConditionTypeCompleted, bmc.ConditionStatusTrue) &&
		!bmc.HasConditionStatus(job.Status.Conditions, bmc.ConditionTypeFailed, bmc.ConditionStatusTrue)
}

// deleteJob deletes the Job as it was read.
func (r *TaskMigrationReconciler) deleteJob(ctx context.Context, job *bmc.Job) error {
	if !job.DeletionTimestamp.IsZero() {
		return nil
	}
	opts := []client.DeleteOption{client.Preconditions{UID: &job.UID, ResourceVersion: &job.ResourceVersion}}
	if err := r.client.Delete(ctx, job, opts...); client.IgnoreNotFound(err) != nil {
		return fmt.Errorf("failed to delete Job %s/%s: %w", job.Namespace, job.Name, err)
	}
	return nil
}

// keep records on task why it was not replaced, and tells with an event when the reason is new.
func (r *TaskMigrationReconciler) keep(ctx context.Context, logger logr.Logger, task *bmcv1.Task, reason string) error {
	reason = "not replaced by a v1alpha2 Job: " + reason
	changed, err := setTranslationReason(ctx, r.client, task, reason)
	if err != nil {
		return err
	}
	if changed {
		logger.Info("bmc Task is kept", "reason", reason)
		r.recorder.Eventf(task, nil, corev1.EventTypeWarning, reasonNotMigrated, "ReplaceWithJob", "%s", reason)
	}
	return nil
}

// SetupWithManager sets up the controller with the Manager.
//
// A Task is reconciled when it changes, which includes its status, and when a Job that replaced a
// Task changes: one that waits for a Task that is gone is deleted.
func (r *TaskMigrationReconciler) SetupWithManager(mgr ctrl.Manager, opts ctrlcontroller.Options) error {
	replacesTask := predicate.NewPredicateFuncs(func(obj client.Object) bool { return obj.GetAnnotations()[AnnotationTask] != "" })
	return ctrl.NewControllerManagedBy(mgr).
		Named("taskmigration").
		WithOptions(opts).
		For(&bmcv1.Task{}).
		Watches(&bmc.Job{}, &handler.EnqueueRequestForObject{}, builder.WithPredicates(replacesTask)).
		Complete(r)
}
