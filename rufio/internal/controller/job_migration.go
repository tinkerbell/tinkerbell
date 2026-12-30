package controller

import (
	"context"
	"fmt"
	"time"

	"github.com/go-logr/logr"
	bmcv1 "github.com/tinkerbell/tinkerbell/api/v1alpha1/bmc"
	"github.com/tinkerbell/tinkerbell/api/v1alpha2/tinkerbell/bmc"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	ctrlcontroller "sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

// taskJobIndexKey indexes bmc Tasks by the name of the Job that controls them: the Job, in the
// namespace of the Task, that a v1alpha1 Job controller created the Task for.
const taskJobIndexKey = ".metadata.controller.job"

// taskJobIndexFunc is the IndexerFunc for taskJobIndexKey.
func taskJobIndexFunc(obj client.Object) []string {
	if ref := jobReference(obj); ref != nil {
		return []string{ref.Name}
	}
	return nil
}

// jobReference returns the reference of a bmc Task to the Job that controls it, or nil when no Job
// does: the Task is then one somebody created to run a single action.
func jobReference(task metav1.Object) *metav1.OwnerReference {
	ref := metav1.GetControllerOf(task)
	if ref == nil || ref.Kind != jobKind {
		return nil
	}
	if gv, err := schema.ParseGroupVersion(ref.APIVersion); err != nil || gv.Group != bmc.GroupVersion.Group {
		return nil
	}
	return ref
}

// jobOfTask maps a bmc Task to the Job that controls it.
func jobOfTask(_ context.Context, task client.Object) []reconcile.Request {
	ref := jobReference(task)
	if ref == nil {
		return nil
	}
	return []reconcile.Request{{NamespacedName: types.NamespacedName{Namespace: task.GetNamespace(), Name: ref.Name}}}
}

// jobTasks returns the bmc Tasks that a Job with the name and namespace of key controls. A Job that
// was deleted and created again has another UID: the Tasks of the first are not those of the second.
func jobTasks(ctx context.Context, c client.Reader, key types.NamespacedName) ([]bmcv1.Task, error) {
	list := &bmcv1.TaskList{}
	if err := c.List(ctx, list, client.InNamespace(key.Namespace), client.MatchingFields{taskJobIndexKey: key.Name}); err != nil {
		return nil, fmt.Errorf("failed to list the Tasks of Job %s: %w", key, err)
	}
	return list.Items, nil
}

// controls reports whether job controls task: whether task is one of its Tasks.
func controls(job *bmc.Job, task *bmcv1.Task) bool {
	ref := jobReference(task)
	return job != nil && ref != nil && ref.UID == job.UID
}

// controlsAny reports whether job controls one of tasks, which then hold what its status does not yet.
func controlsAny(job *bmc.Job, tasks []bmcv1.Task) bool {
	for i := range tasks {
		if controls(job, &tasks[i]) {
			return true
		}
	}
	return false
}

// JobMigrationReconciler moves the bmc Tasks of a Job into the Job.
//
// A v1alpha1 Job controller ran the actions of a Job through bmc Tasks: it created one Task per
// action, in order, each when the one before it had completed, and read how far the Job was from
// them. A Job now runs its operations itself and records that in its status (completedOperations and
// the Running condition, see JobReconciler). The Tasks a Job still has are from before the upgrade,
// and they hold what its status lacks. For each such Job this controller:
//
//   - finds its Tasks, those the Job controls;
//   - maps them: the operations that are done, the one that was performed and is not known to be done,
//     and why the Job failed;
//   - writes that to the status of the Job, unless the Job changed since it was read;
//   - deletes the Tasks.
//
// It also deletes the Tasks of Jobs that are gone, which is what the garbage collector does where there
// is one. Tasks that no Job controls are not its business: the TaskReconciler runs those.
type JobMigrationReconciler struct {
	client client.Client
	// reader reads Jobs from the API server rather than the cache: a Job that the cache does not show
	// yet must not be taken for one that is gone, because its Tasks would be deleted with nothing kept
	// of them.
	reader  client.Reader
	nowFunc func() time.Time
}

// NewJobMigrationReconciler returns a new JobMigrationReconciler. reader is used to read the Jobs
// themselves; it should not be a cache.
func NewJobMigrationReconciler(c client.Client, reader client.Reader) *JobMigrationReconciler {
	return &JobMigrationReconciler{client: c, reader: reader, nowFunc: time.Now}
}

//+kubebuilder:rbac:groups=bmc.tinkerbell.org,resources=jobs,verbs=get;list;watch
//+kubebuilder:rbac:groups=bmc.tinkerbell.org,resources=jobs/status,verbs=get;patch
//+kubebuilder:rbac:groups=bmc.tinkerbell.org,resources=tasks,verbs=get;list;watch;delete

// Reconcile moves the bmc Tasks of a Job into the Job, and deletes them.
func (r *JobMigrationReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	logger := ctrl.LoggerFrom(ctx).WithName("controllers/JobMigration").WithValues("job", req.NamespacedName)

	tasks, err := jobTasks(ctx, r.client, req.NamespacedName)
	if err != nil {
		return ctrl.Result{}, err
	}
	if len(tasks) == 0 {
		return ctrl.Result{}, nil
	}

	job := &bmc.Job{}
	if err := r.reader.Get(ctx, req.NamespacedName, job); err != nil {
		if !apierrors.IsNotFound(err) {
			return ctrl.Result{}, fmt.Errorf("failed to get Job %s: %w", req.NamespacedName, err)
		}
		job = nil
	}

	var own, left []*bmcv1.Task
	for i := range tasks {
		if controls(job, &tasks[i]) {
			own = append(own, &tasks[i])
		} else {
			left = append(left, &tasks[i])
		}
	}

	// A Job that is being deleted takes its Tasks with it: they are deleted here once it is gone.
	if len(own) > 0 && job.DeletionTimestamp.IsZero() {
		if err := r.migrate(ctx, logger, job, own); err != nil {
			return ctrl.Result{}, err
		}
	}

	for _, task := range left {
		if err := r.delete(ctx, task); err != nil {
			return ctrl.Result{}, err
		}
	}
	if len(left) > 0 {
		logger.Info("deleted the bmc Tasks of a Job that is gone", "tasks", len(left))
	}

	return ctrl.Result{}, nil
}

// migrate records in the status of job what its Tasks say, and then deletes them.
func (r *JobMigrationReconciler) migrate(ctx context.Context, logger logr.Logger, job *bmc.Job, tasks []*bmcv1.Task) error {
	progress, ordered, err := progressOf(job, tasks)
	if err != nil {
		// Nothing changes until the Job does.
		return reconcile.TerminalError(fmt.Errorf("reading the progress of Job %s/%s from its Tasks: %w", job.Namespace, job.Name, err))
	}

	before := job.DeepCopy()
	r.record(job, progress)
	if !equality.Semantic.DeepEqual(before.Status, job.Status) {
		// The status is what the Tasks said when the Job was read. A Job that changed since is read again.
		patch := client.MergeFromWithOptions(before, client.MergeFromWithOptimisticLock{})
		if err := r.client.Status().Patch(ctx, job, patch); err != nil {
			return fmt.Errorf("failed to patch Job %s/%s status: %w", job.Namespace, job.Name, err)
		}
	}

	// Only now: a Task that is deleted before the status is written is progress that is lost.
	for _, task := range ordered {
		if err := r.delete(ctx, task); err != nil {
			return err
		}
	}
	logger.Info("moved the bmc Tasks of the Job into its status and deleted them", "tasks", len(ordered), "completedOperations", job.Status.CompletedOperations)

	return nil
}

// taskProgress is how far the Tasks of a Job say the Job got.
type taskProgress struct {
	// done is the number of operations of the Job that are done.
	done int
	// performedAt is when the operation after those was performed, when it was and is not known to be
	// done: its Task had started and had neither completed nor failed.
	performedAt *metav1.Time
	// failure says why the Job failed, when a Task did.
	failure string
	// failedTask is the message a v1alpha1 Job controller gave a Job for that Task. It only named the
	// Task, and the Task is where the reason was.
	failedTask string
}

// progressOf reads the progress of job from its Tasks, and returns the Tasks in the order to delete
// them in.
//
// A v1alpha1 Job controller created the Task of an action only when the Tasks of all the actions before
// it had completed, and named each for the index of its action. So the Task of the last action says how
// far the Job got, and the actions before it are done whether their Tasks are still there or not. That
// Task is deleted last: should deleting be interrupted, the Tasks that are left say the same.
//
// An action is not an operation: one v1alpha1 action converts to any number of v1alpha2 operations
// (see bmcv1.ActionsToV1Alpha2Operations). The actions are those of the Job in v1alpha1, which its
// conversion keeps. A Task ran the first operation of its action, and an action whose Task completed
// is done.
func progressOf(job *bmc.Job, tasks []*bmcv1.Task) (taskProgress, []*bmcv1.Task, error) {
	old := &bmcv1.Job{}
	if err := old.ConvertFrom(job); err != nil {
		return taskProgress{}, nil, fmt.Errorf("converting the Job to v1alpha1: %w", err)
	}
	actions, ops := old.Spec.Tasks, job.Spec.Operations
	// operationsOf is the number of operations the first n actions are.
	operationsOf := func(n int) int {
		return min(len(bmcv1.ActionsToV1Alpha2Operations(actions[:min(n, len(actions))])), len(ops))
	}

	byName := make(map[string]*bmcv1.Task, len(tasks))
	for _, t := range tasks {
		byName[t.Name] = t
	}
	var (
		ordered []*bmcv1.Task
		last    *bmcv1.Task
		index   int
	)
	for i := range actions {
		name := bmcv1.FormatTaskName(*old, i)
		if t, ok := byName[name]; ok {
			last, index = t, i
			ordered = append(ordered, t)
			delete(byName, name)
		}
	}
	// A Task that is not named for an action says nothing. It is deleted before the others.
	for _, t := range tasks {
		if _, ok := byName[t.Name]; ok {
			ordered = append([]*bmcv1.Task{t}, ordered...)
		}
	}
	if last == nil {
		return taskProgress{}, ordered, nil
	}

	p := taskProgress{done: operationsOf(index)}
	hasOperation := operationsOf(index+1) > p.done
	switch {
	case last.HasCondition(bmcv1.TaskCompleted, bmcv1.ConditionTrue):
		p.done = operationsOf(index + 1)
	case last.HasCondition(bmcv1.TaskFailed, bmcv1.ConditionTrue):
		reason := "the Task recorded no reason"
		for _, c := range last.Status.Conditions {
			if c.Type == bmcv1.TaskFailed && c.Status == bmcv1.ConditionTrue && c.Message != "" {
				reason = c.Message
			}
		}
		p.failedTask = fmt.Sprintf("task %s/%s failed", last.Namespace, last.Name)
		p.failure = fmt.Sprintf("%s: %s", p.failedTask, reason)
		if hasOperation {
			p.failure = fmt.Sprintf("operation %d of %d (%s) failed: %s", p.done+1, len(ops), describeOperation(ops[p.done]), reason)
		}
	case !last.Status.StartTime.IsZero() && hasOperation:
		p.performedAt = last.Status.StartTime
	}

	return p, ordered, nil
}

// record writes the progress its Tasks say job made to its status, in the terms of the JobReconciler:
// the number of operations that are done, a Running condition updated when the operation after those
// was performed, which the JobReconciler then waits for rather than performing it again, and a Failed
// condition that says why.
//
// It does not take anything back: the number of operations that are done only grows, and a Job that
// completed or failed stays so.
func (r *JobMigrationReconciler) record(job *bmc.Job, p taskProgress) {
	ops := job.Spec.Operations
	completed := bmc.HasConditionStatus(job.Status.Conditions, bmc.ConditionTypeCompleted, bmc.ConditionStatusTrue)
	failed := bmc.HasConditionStatus(job.Status.Conditions, bmc.ConditionTypeFailed, bmc.ConditionStatusTrue)

	done := p.done
	if completed {
		done = len(ops)
	}
	if int(job.Status.CompletedOperations) < done {
		job.Status.CompletedOperations = int32(done) //nolint:gosec // bounded by the number of operations.
	}

	switch {
	case p.failure != "" && failed:
		// The Task that the Job's message names is deleted, so the message says what the Task said.
		for i, c := range job.Status.Conditions {
			if c.Type == bmc.ConditionTypeFailed && c.Message == p.failedTask {
				job.Status.Conditions[i].Message = p.failure
			}
		}
	case p.failure != "" && !completed:
		job.Status.Conditions = bmc.SetCondition(job.Status.Conditions, bmc.Condition{
			Type:               bmc.ConditionTypeFailed,
			Status:             bmc.ConditionStatusTrue,
			Message:            p.failure,
			LastUpdateTime:     metav1.NewTime(r.nowFunc()),
			ObservedGeneration: job.Generation,
		})
	case p.performedAt != nil && !completed && !failed && int(job.Status.CompletedOperations) == p.done && p.done < len(ops):
		job.Status.Conditions = bmc.SetCondition(job.Status.Conditions, bmc.Condition{
			Type:               bmc.ConditionTypeRunning,
			Status:             bmc.ConditionStatusTrue,
			Message:            fmt.Sprintf("operation %d of %d: %s", p.done+1, len(ops), describeOperation(ops[p.done])),
			LastUpdateTime:     *p.performedAt,
			ObservedGeneration: job.Generation,
		})
	}
}

// delete deletes the Task as it was read. One that changed since is not deleted: it is read again.
func (r *JobMigrationReconciler) delete(ctx context.Context, task *bmcv1.Task) error {
	return deleteTask(ctx, r.client, task)
}

// deleteTask deletes the Task as it was read. One that changed since is not deleted: it is read again.
func deleteTask(ctx context.Context, c client.Client, task *bmcv1.Task) error {
	if !task.DeletionTimestamp.IsZero() {
		return nil
	}
	opts := []client.DeleteOption{
		client.PropagationPolicy(metav1.DeletePropagationBackground),
		client.Preconditions{UID: &task.UID, ResourceVersion: &task.ResourceVersion},
	}
	if err := c.Delete(ctx, task, opts...); client.IgnoreNotFound(err) != nil {
		return fmt.Errorf("failed to delete Task %s/%s: %w", task.Namespace, task.Name, err)
	}
	return nil
}

// SetupWithManager sets up the controller with the Manager. It needs the taskJobIndexKey index.
//
// A Job is reconciled when one of its Tasks changes, which includes every Task that is there when the
// controller starts, and when the Job is deleted: where nothing collects garbage (the embedded API
// server), its Tasks would be left behind.
func (r *JobMigrationReconciler) SetupWithManager(mgr ctrl.Manager, opts ctrlcontroller.Options) error {
	return ctrl.NewControllerManagedBy(mgr).
		Named("jobmigration").
		WithOptions(opts).
		Watches(&bmcv1.Task{}, handler.EnqueueRequestsFromMapFunc(jobOfTask)).
		Watches(&bmc.Job{}, &handler.EnqueueRequestForObject{}, builder.WithPredicates(onlyDeletions())).
		Complete(r)
}
