/*
Copyright 2022 Tinkerbell.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package controller

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	v1alpha1 "github.com/tinkerbell/tinkerbell/api/v1alpha1/tinkerbell"

	bmclib "github.com/bmc-toolbox/bmclib/v2"
	"github.com/go-logr/logr"
	"github.com/tinkerbell/tinkerbell/api/conversion"
	bmcv1 "github.com/tinkerbell/tinkerbell/api/v1alpha1/bmc"
	v1alpha2 "github.com/tinkerbell/tinkerbell/api/v1alpha2/tinkerbell"
	"github.com/tinkerbell/tinkerbell/api/v1alpha2/tinkerbell/bmc"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	ctrlcontroller "sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

// machineKind is the kind a Hardware's v1alpha1 bmcRef names for a bmc Machine.
const machineKind = "Machine"

// JobReconciler reconciles a Job object.
type JobReconciler struct {
	client client.Client
	// reader reads Jobs from the API server rather than the cache: whether the
	// current operation was already performed is recorded in the Job status, and
	// a stale read must never perform it twice.
	reader           client.Reader
	bmcClientFactory ClientFunc
	nowFunc          func() time.Time
	// tasks says whether the bmc Task kind is installed, and with it the Tasks a v1alpha1 Job
	// controller ran the actions of a Job through. A Job that still has some waits for its migration.
	tasks bool
}

// NewJobReconciler returns a new JobReconciler. reader is used to read the Jobs
// themselves; it should not be a cache.
func NewJobReconciler(c client.Client, reader client.Reader, bmcClientFactory ClientFunc) *JobReconciler {
	return &JobReconciler{
		client:           c,
		reader:           reader,
		bmcClientFactory: bmcClientFactory,
		nowFunc:          time.Now,
		tasks:            true,
	}
}

//+kubebuilder:rbac:groups=bmc.tinkerbell.org,resources=jobs,verbs=get;list;watch;create;update;patch;delete
//+kubebuilder:rbac:groups=bmc.tinkerbell.org,resources=jobs/status,verbs=get;update;patch
//+kubebuilder:rbac:groups=bmc.tinkerbell.org,resources=jobs/finalizers,verbs=update
//+kubebuilder:rbac:groups=bmc.tinkerbell.org,resources=machines,verbs=get;list;watch
//+kubebuilder:rbac:groups=bmc.tinkerbell.org,resources=tasks,verbs=get;list;watch
//+kubebuilder:rbac:groups=tinkerbell.org,resources=hardware,verbs=get;list;watch
//+kubebuilder:rbac:groups="",resources=configmaps,verbs=get

// Reconcile runs a Job: it performs its operations against the BMC in order,
// one at a time.
//
// The status records the progress: completedOperations counts the operations
// that are done, and while the Job is Running, the Running condition's
// lastUpdateTime is when the next operation (index completedOperations) was
// performed. That operation is then only waited for (a power action until the
// BMC reports the power state it asked for), never performed again.
//
// A Job that a v1alpha1 Job controller began has its progress in bmc Tasks instead. It is not run
// before the JobMigrationReconciler has moved them into its status: run from the status it has, the
// Job would perform again what its Tasks performed.
func (r *JobReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	logger := ctrl.LoggerFrom(ctx).WithName("controllers/Job").WithValues("job", req.NamespacedName)
	logger.Info("Reconciling Job")

	// The Tasks are listed before the Job is read. They are deleted after their progress is in the
	// status, so a Job that is read once its Tasks are gone has it.
	var tasks []bmcv1.Task
	if r.tasks {
		var err error
		if tasks, err = jobTasks(ctx, r.client, req.NamespacedName); err != nil {
			return ctrl.Result{}, err
		}
	}

	job := &bmc.Job{}
	if err := r.reader.Get(ctx, req.NamespacedName, job); err != nil {
		if client.IgnoreNotFound(err) == nil {
			return ctrl.Result{}, nil
		}
		logger.Error(err, "Failed to get Job")
		return ctrl.Result{}, err
	}

	// Deletion is a noop.
	if !job.DeletionTimestamp.IsZero() {
		return ctrl.Result{}, nil
	}

	// Job is Completed or Failed is noop.
	if bmc.HasConditionStatus(job.Status.Conditions, bmc.ConditionTypeCompleted, bmc.ConditionStatusTrue) ||
		bmc.HasConditionStatus(job.Status.Conditions, bmc.ConditionTypeFailed, bmc.ConditionStatusTrue) {
		return ctrl.Result{}, nil
	}

	// A Job that replaced a bmc Task is a record of the Task, which ran the action. Its status comes
	// from the Task (see TaskMigrationReconciler); the Job itself is never run.
	if awaitsTask(job) {
		logger.Info("not running a Job that replaced a bmc Task: its status comes from the Task")
		return ctrl.Result{}, nil
	}

	// Deleting its last Task reconciles the Job again.
	if controlsAny(job, tasks) {
		logger.Info("waiting for the bmc Tasks of the Job to be moved into its status")
		return ctrl.Result{}, nil
	}

	before := job.DeepCopy()
	result, err := r.run(ctx, logger, job)
	if !equality.Semantic.DeepEqual(before.Status, job.Status) {
		// A Job deleted while it was reconciled (a Workflow's cleanup deletes its Jobs) has no status to
		// update, and its cache can lag behind: NotFound is not an error.
		if patchErr := client.IgnoreNotFound(r.client.Status().Patch(ctx, job, client.MergeFrom(before))); patchErr != nil {
			// Not terminal, whatever err is: the status must still be written.
			if err != nil {
				logger.Error(err, "Job step failed and its status could not be recorded")
			}
			return ctrl.Result{}, fmt.Errorf("failed to patch Job %s/%s status: %w", job.Namespace, job.Name, patchErr)
		}
	}

	return result, err
}

// run advances job and updates its status in place.
func (r *JobReconciler) run(ctx context.Context, logger logr.Logger, job *bmc.Job) (ctrl.Result, error) {
	ops := job.Spec.Operations
	completed := int(job.Status.CompletedOperations)
	performedAt, performed := r.performedAt(job)

	if !performed && job.Status.StartTime == nil {
		now := metav1.NewTime(r.nowFunc())
		job.Status.StartTime = &now
	}

	if completed >= len(ops) {
		r.complete(job)
		return ctrl.Result{}, nil
	}

	// An operation that was performed and is not done yet fails once it runs
	// longer than its timeout.
	if performed {
		if running := r.nowFunc().Sub(performedAt); running >= operationTimeout(ops[completed]) {
			err := fmt.Errorf("operation %d of %d (%s) timed out after %s", completed+1, len(ops), describeOperation(ops[completed]), running.Round(time.Second))
			r.setCondition(job, bmc.ConditionTypeFailed, err.Error())
			return ctrl.Result{}, reconcile.TerminalError(err)
		}
	}

	// Resolve what the operations still to run need from the cluster before connecting to the BMC,
	// so a bad reference is retried instead of failing the Job after earlier operations have
	// already changed the machine.
	next := completed
	if performed {
		next++
	}
	certs, err := resolveCertificates(ctx, r.client, job.Namespace, ops, next)
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("job %s/%s: %w", job.Namespace, job.Name, err)
	}

	target, err := r.connection(ctx, job)
	if err != nil {
		if errors.Is(err, errNoBMC) {
			r.setCondition(job, bmc.ConditionTypeFailed, err.Error())
			return ctrl.Result{}, reconcile.TerminalError(err)
		}
		// Requeue: the Hardware, Machine or Secret may not exist yet.
		return ctrl.Result{}, fmt.Errorf("get Job %s/%s BMC connection: %w", job.Namespace, job.Name, err)
	}
	// No operation is performed against a BMC whose Hardware disables its Jobs. An operation
	// performed already is still waited for.
	if !performed && r.failIfJobsDisabled(job, target, completed) {
		return ctrl.Result{}, reconcile.TerminalError(errJobsDisabled)
	}
	creds, err := resolveCredentials(ctx, r.client, target.namespace, target.conn)
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("resolving connection secret for Job %s/%s: %w", job.Namespace, job.Name, err)
	}
	logger = logger.WithValues("host", target.conn.Host)
	ops = resolveOperations(ops, bootTarget{hardware: target.hardware})

	bmcClient, err := r.bmcClientFactory(ctx, logger, target.conn, creds)
	if err != nil {
		if performed {
			// BMCs are routinely slow or unreachable for a few seconds right after a
			// power action. Only fail once the operation times out.
			logger.V(1).Info("BMC connection failed while checking a performed operation, will retry", "error", err.Error(), "requeueAfter", powerActionRequeueAfter)
			return ctrl.Result{RequeueAfter: powerActionRequeueAfter}, nil
		}
		logger.Error(err, "BMC connection failed")
		r.setCondition(job, bmc.ConditionTypeFailed, fmt.Sprintf("Failed to connect to BMC: %v", err))
		return ctrl.Result{}, reconcile.TerminalError(err)
	}
	defer closeBMC(ctx, logger, bmcClient)

	for completed < len(ops) {
		// Between operations of the Job, before the next one is performed.
		if !performed && completed > 0 && r.failIfJobsDisabled(job, target, completed) {
			return ctrl.Result{}, reconcile.TerminalError(errJobsDisabled)
		}
		op := ops[completed]
		oplog := logger.WithValues("operation", completed+1, "action", describeOperation(op))
		if !performed {
			oplog.Info("performing operation")
			opCtx, cancel := context.WithTimeout(ctx, operationTimeout(op))
			err := runOperation(opCtx, oplog, op, bmcClient, certs[completed])
			cancel()
			if err != nil {
				md := bmcClient.GetMetadata()
				oplog.Info("failed to perform operation", "providersAttempted", md.ProvidersAttempted, "error", err.Error())
				err = fmt.Errorf("operation %d of %d (%s) failed: %w", completed+1, len(ops), describeOperation(op), err)
				r.setCondition(job, bmc.ConditionTypeFailed, err.Error())
				return ctrl.Result{}, reconcile.TerminalError(err)
			}
			r.setCondition(job, bmc.ConditionTypeRunning, fmt.Sprintf("operation %d of %d: %s", completed+1, len(ops), describeOperation(op)))
		}

		done, err := operationDone(ctx, oplog, op, bmcClient)
		if err != nil {
			oplog.Info("checking the operation failed, will retry", "error", err.Error(), "requeueAfter", powerActionRequeueAfter)
			return ctrl.Result{RequeueAfter: powerActionRequeueAfter}, nil
		}
		if !done {
			oplog.Info("operation not done yet", "requeueAfter", powerActionRequeueAfter)
			return ctrl.Result{RequeueAfter: powerActionRequeueAfter}, nil
		}
		completed++
		job.Status.CompletedOperations = int32(completed) //nolint:gosec // bounded by the number of operations.
		performed = false
	}

	r.complete(job)
	return ctrl.Result{}, nil
}

// errJobsDisabled is the error of a Job that is not run because its Hardware disables Jobs.
var errJobsDisabled = errors.New("job execution is disabled on the BMC")

// failIfJobsDisabled fails job when the Hardware it is for has spec.bmc.jobs.disabled set, and
// reports whether it did. completed is the number of operations that are done: the Job stops
// before the next one. Jobs that are not for a Hardware are not affected.
func (r *JobReconciler) failIfJobsDisabled(job *bmc.Job, target *jobConnection, completed int) bool {
	hw := target.hardware
	if hw == nil || !jobsDisabled(hw) {
		return false
	}
	msg := fmt.Sprintf("Job execution is disabled on its BMC: Hardware %s/%s has spec.bmc.jobs.disabled set", hw.Namespace, hw.Name)
	if completed > 0 {
		msg += fmt.Sprintf("; stopped before the next operation, %d of %d operations completed", completed, len(job.Spec.Operations))
	} else {
		msg += "; no operation was performed"
	}
	r.setCondition(job, bmc.ConditionTypeFailed, msg)
	return true
}

// jobsDisabled reports whether hw disables the Jobs of its BMC.
func jobsDisabled(hw *v1alpha2.Hardware) bool {
	return hw.Spec.BMC != nil && hw.Spec.BMC.Jobs != nil && hw.Spec.BMC.Jobs.Disabled != nil && *hw.Spec.BMC.Jobs.Disabled
}

// performedAt returns when the operation the Job is at was performed, if it was.
// That is the Running condition's lastUpdateTime: it is only recorded, and
// changed, when an operation is performed.
func (r *JobReconciler) performedAt(job *bmc.Job) (time.Time, bool) {
	for _, c := range job.Status.Conditions {
		if c.Type == bmc.ConditionTypeRunning && c.Status == bmc.ConditionStatusTrue && !c.LastUpdateTime.IsZero() {
			return c.LastUpdateTime.Time, true
		}
	}
	return time.Time{}, false
}

// complete marks the Job completed. Like a v1alpha1 Job, it keeps its Running
// condition.
func (r *JobReconciler) complete(job *bmc.Job) {
	if !bmc.HasConditionStatus(job.Status.Conditions, bmc.ConditionTypeRunning, bmc.ConditionStatusTrue) {
		r.setCondition(job, bmc.ConditionTypeRunning, "")
	}
	r.setCondition(job, bmc.ConditionTypeCompleted, "")
	now := metav1.NewTime(r.nowFunc())
	job.Status.CompletionTime = &now
}

// setCondition sets the condition t of the Job to True. A Job's conditions
// never become False: a v1alpha1 Job's never did.
func (r *JobReconciler) setCondition(job *bmc.Job, t bmc.ConditionType, message string) {
	job.Status.Conditions = bmc.SetCondition(job.Status.Conditions, bmc.Condition{
		Type:               t,
		Status:             bmc.ConditionStatusTrue,
		Message:            message,
		LastUpdateTime:     metav1.NewTime(r.nowFunc()),
		ObservedGeneration: job.Generation,
	})
}

// errNoBMC is returned for Jobs that name no BMC at all.
var errNoBMC = errors.New("job has no connection, hardwareRef or machine")

// jobConnection is the BMC a Job runs against.
type jobConnection struct {
	conn *bmc.Connection
	// namespace is where the connection's Secrets and ConfigMap are read: the namespace of the object
	// that holds the connection.
	namespace string
	// hardware is the Hardware the Job is for, if it is for one.
	hardware *v1alpha2.Hardware
}

// connection returns the BMC connection of the Job, in order: its own
// connection; the BMC connection of the Hardware it refers to; for Jobs created
// through v1alpha1, the connection of the bmc Machine they named or, once that
// Machine is gone, the connection the Hardware that named it got from it.
func (r *JobReconciler) connection(ctx context.Context, job *bmc.Job) (*jobConnection, error) {
	if job.Spec.Connection != nil {
		return &jobConnection{conn: job.Spec.Connection, namespace: job.Namespace}, nil
	}

	if ref := job.Spec.HardwareRef; ref != nil && ref.Name != "" {
		hw := &v1alpha2.Hardware{}
		if err := r.client.Get(ctx, types.NamespacedName{Namespace: job.Namespace, Name: ref.Name}, hw); err != nil {
			return nil, fmt.Errorf("failed to get Hardware %s/%s: %w", job.Namespace, ref.Name, err)
		}
		if hasBMCConnection(hw) {
			return &jobConnection{conn: &hw.Spec.BMC.Connection, namespace: hw.Namespace, hardware: hw}, nil
		}
		// Hardware created through v1alpha1 whose Machine is not translated yet.
		if ref := v1alpha1.HardwareBMCRef(hw); ref != nil && ref.Kind == machineKind {
			conn, err := machineConnection(ctx, r.client, hw.Namespace, ref.Name)
			if err != nil {
				return nil, err
			}
			return &jobConnection{conn: conn, namespace: hw.Namespace, hardware: hw}, nil
		}
		return nil, fmt.Errorf("hardware %s/%s has no BMC connection", hw.Namespace, hw.Name)
	}

	if ns, name, ok := strings.Cut(job.Annotations[conversion.AnnotationMachine], "/"); ok {
		return r.machineJobConnection(ctx, ns, name)
	}

	return nil, errNoBMC
}

// machineJobConnection returns the connection of a Job that names the bmc Machine namespace/name, as
// a v1alpha1 Job does: the Machine's, or once the Machine is gone, the one of the Hardware it was
// moved into.
func (r *JobReconciler) machineJobConnection(ctx context.Context, namespace, name string) (*jobConnection, error) {
	// The Hardware the Machine belongs to says the firmware the Job's boot devices use.
	// Without one (none, or an ambiguous link) boot devices use UEFI, as they do for any Job without a Hardware.
	hw, _ := findLinkedHardware(ctx, r.client, namespace, name)
	conn, err := machineConnection(ctx, r.client, namespace, name)
	if err == nil {
		return &jobConnection{conn: conn, namespace: namespace, hardware: hw}, nil
	}
	if !apierrors.IsNotFound(err) && !meta.IsNoMatchError(err) {
		return nil, err
	}
	// The Machine is gone, or its kind is. Its connection is in the Hardware it was migrated into.
	if hw != nil && hasBMCConnection(hw) {
		return &jobConnection{conn: &hw.Spec.BMC.Connection, namespace: hw.Namespace, hardware: hw}, nil
	}
	// Several Hardware named the Machine, and each got its connection.
	moved, listErr := migratedHardware(ctx, r.client, namespace, name)
	if listErr != nil {
		return nil, listErr
	}
	if len(moved) > 0 {
		return &jobConnection{conn: &moved[0].Spec.BMC.Connection, namespace: moved[0].Namespace}, nil
	}
	return nil, err
}

// hasBMCConnection reports whether hw has a BMC connection: its spec.bmc is the connection.
func hasBMCConnection(hw *v1alpha2.Hardware) bool {
	return hw.Spec.BMC != nil && hw.Spec.BMC.Host != ""
}

// machineConnection returns the connection of a bmc Machine in its v1alpha2 form.
func machineConnection(ctx context.Context, c client.Client, namespace, name string) (*bmc.Connection, error) {
	machine := &bmcv1.Machine{}
	if err := c.Get(ctx, types.NamespacedName{Namespace: namespace, Name: name}, machine); err != nil {
		return nil, fmt.Errorf("failed to get Machine %s/%s: %w", namespace, name, err)
	}
	return connectionOf(machine)
}

// closeBMC closes a BMC session, logging the outcome.
func closeBMC(ctx context.Context, logger logr.Logger, bmcClient *bmclib.Client) {
	if err := bmcClient.Close(ctx); err != nil {
		md := bmcClient.GetMetadata()
		logger.Error(err, "BMC close connection failed", "providersAttempted", md.ProvidersAttempted)
		return
	}
	md := bmcClient.GetMetadata()
	logger.Info("BMC connection closed", "successfulCloseConns", md.SuccessfulCloseConns, "providersAttempted", md.ProvidersAttempted, "successfulProvider", md.SuccessfulProvider)
}

// SetupWithManager sets up the controller with the Manager.
//
// Only changes to a Job's spec start a reconcile: its status is written here and
// the next step of a running Job is requeued explicitly, so a status update does
// not cause another round of BMC calls.
//
// tasks says whether the bmc Task kind is installed. When it is, the controller needs the
// taskJobIndexKey index, and a Job that waited for its Tasks to be migrated is reconciled when the last
// of them is deleted.
func (r *JobReconciler) SetupWithManager(_ context.Context, mgr ctrl.Manager, opts ctrlcontroller.Options, tasks bool) error {
	r.tasks = tasks
	b := ctrl.NewControllerManagedBy(mgr).
		WithOptions(opts).
		For(&bmc.Job{}, builder.WithPredicates(predicate.GenerationChangedPredicate{}))
	if tasks {
		b = b.Watches(&bmcv1.Task{}, handler.EnqueueRequestsFromMapFunc(jobOfTask), builder.WithPredicates(onlyDeletions()))
	}
	return b.Complete(r)
}
