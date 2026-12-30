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
	"time"

	bmclib "github.com/bmc-toolbox/bmclib/v2"
	"github.com/go-logr/logr"
	"github.com/tinkerbell/tinkerbell/api/v1alpha1/bmc"
	bmcv2 "github.com/tinkerbell/tinkerbell/api/v1alpha2/tinkerbell/bmc"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	utilerrors "k8s.io/apimachinery/pkg/util/errors"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	ctrlcontroller "sigs.k8s.io/controller-runtime/pkg/controller"
)

// TaskReconciler reconciles a Task object.
type TaskReconciler struct {
	client           client.Client
	bmcClientFactory ClientFunc
}

// NewTaskReconciler returns a new TaskReconciler.
func NewTaskReconciler(c client.Client, bmcClientFactory ClientFunc) *TaskReconciler {
	return &TaskReconciler{
		client:           c,
		bmcClientFactory: bmcClientFactory,
	}
}

//+kubebuilder:rbac:groups=bmc.tinkerbell.org,resources=tasks,verbs=get;list;watch;create;update;patch;delete
//+kubebuilder:rbac:groups=bmc.tinkerbell.org,resources=tasks/status,verbs=get;update;patch
//+kubebuilder:rbac:groups=bmc.tinkerbell.org,resources=tasks/finalizers,verbs=update

// Reconcile runs a Task.
// Establishes a connection to the BMC.
// Runs the specified action in the Task.
// The Tasks of a Job are not run: see JobMigrationReconciler.
func (r *TaskReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	logger := ctrl.LoggerFrom(ctx).WithName("controllers/Task").WithValues("task", req.NamespacedName)
	logger.Info("Reconciling Task")

	// Fetch the Task object
	task := &bmc.Task{}
	if err := r.client.Get(ctx, req.NamespacedName, task); err != nil {
		if apierrors.IsNotFound(err) {
			return ctrl.Result{}, nil
		}

		logger.Error(err, "Failed to get Task")
		return ctrl.Result{}, err
	}

	// Deletion is a noop.
	if !task.DeletionTimestamp.IsZero() {
		return ctrl.Result{}, nil
	}

	// The Task of a Job is one a v1alpha1 Job controller ran an action of the Job through. A Job runs
	// its operations itself now, starting from what its Tasks say (see JobMigrationReconciler), so
	// running the Task here as well would perform the action twice.
	if jobReference(task) != nil {
		return ctrl.Result{}, nil
	}

	// Task is Completed or Failed is noop.
	if task.HasCondition(bmc.TaskFailed, bmc.ConditionTrue) ||
		task.HasCondition(bmc.TaskCompleted, bmc.ConditionTrue) {
		return ctrl.Result{}, nil
	}

	// Create a patch from the initial Task object
	// Patch is used to update Status after reconciliation
	// The optimistic lock keeps a reconcile that outlives its Task, deleted and replaced by one of the
	// same name, from patching the replacement's status.
	taskPatch := client.MergeFromWithOptions(task.DeepCopy(), client.MergeFromWithOptimisticLock{})
	logger = logger.WithValues("action", task.Spec.Task, "host", task.Spec.Connection.Host)

	return r.doReconcile(ctx, task, taskPatch, logger)
}

func (r *TaskReconciler) doReconcile(ctx context.Context, task *bmc.Task, taskPatch client.Patch, logger logr.Logger) (ctrl.Result, error) {
	conn := &bmcv2.Connection{}
	if err := bmc.Convert_v1alpha1_Task_To_v1alpha2_Connection(task, conn, nil); err != nil {
		return ctrl.Result{}, fmt.Errorf("task %s/%s connection: %w", task.Namespace, task.Name, err)
	}
	// Requeue if error fetching secret
	creds, err := resolveCredentials(ctx, r.client, task.Namespace, conn)
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("resolving connection secret for task %s/%s: %w", task.Namespace, task.Name, err)
	}

	// A Task that already ran its action must not be failed because a later status check could not
	// reach the BMC: BMCs are routinely slow or unreachable for a few seconds right after a power
	// action. Only fail such a Task once it exceeds the task timeout.
	started := !task.Status.StartTime.IsZero()
	if started {
		jobRunningTime := time.Since(task.Status.StartTime.Time)
		if jobRunningTime >= defaultOperationTimeout {
			timeOutErr := fmt.Errorf("bmc task timeout: %s", jobRunningTime)
			// Set Task Condition Failed True
			task.SetCondition(bmc.TaskFailed, bmc.ConditionTrue, bmc.WithTaskConditionMessage(timeOutErr.Error()))
			patchErr := r.patchStatus(ctx, task, taskPatch)
			if patchErr != nil {
				return ctrl.Result{}, utilerrors.NewAggregate([]error{patchErr, timeOutErr})
			}

			return ctrl.Result{}, timeOutErr
		}
	}

	// Resolve what the action needs from the cluster before connecting to the BMC, so a bad
	// reference is retried instead of failing the Task. Only needed for a new run.
	var certificatePEM string
	if ci := certificateImport(actionOperation(task.Spec.Task)); ci != nil && !started {
		var err error
		certificatePEM, err = resolveCertificatePEM(ctx, r.client, task.Namespace, ci.CertificatePEMConfigMapRef)
		if err != nil {
			return ctrl.Result{}, fmt.Errorf("resolving certificatePEMConfigMapRef for task %s/%s: %w", task.Namespace, task.Name, err)
		}
	}

	// Initializing BMC Client
	bmcClient, err := r.bmcClientFactory(ctx, logger, conn, creds)
	if err != nil {
		if started {
			logger.V(1).Info("BMC connection failed while checking the status of a started task, will retry", "error", err.Error(), "requeueAfter", powerActionRequeueAfter)
			return ctrl.Result{RequeueAfter: powerActionRequeueAfter}, nil
		}
		logger.Error(err, "BMC connection failed", "host", task.Spec.Connection.Host)
		task.SetCondition(bmc.TaskFailed, bmc.ConditionTrue, bmc.WithTaskConditionMessage(fmt.Sprintf("Failed to connect to BMC: %v", err)))
		patchErr := r.patchStatus(ctx, task, taskPatch)
		if patchErr != nil {
			return ctrl.Result{}, utilerrors.NewAggregate([]error{patchErr, err})
		}

		return ctrl.Result{}, err
	}
	defer closeBMC(ctx, logger, bmcClient)

	// Task has StartTime, we check the status.
	// Requeue if actions did not complete.
	if started {
		result, err := r.checkTaskStatus(ctx, logger, task.Spec.Task, bmcClient)
		if err != nil {
			return result, fmt.Errorf("bmc task status check: %w", err)
		}

		if !result.IsZero() {
			return result, nil
		}

		// Set the Task CompletionTime
		now := metav1.Now()
		task.Status.CompletionTime = &now
		// Set Task Condition Completed True
		task.SetCondition(bmc.TaskCompleted, bmc.ConditionTrue)
		if err := r.patchStatus(ctx, task, taskPatch); err != nil {
			return result, err
		}

		return result, nil
	}

	logger.Info("new task run")

	// Set the Task StartTime
	now := metav1.Now()
	task.Status.StartTime = &now
	// run the specified Task in Task
	if err := r.runTask(ctx, logger, task.Spec.Task, bmcClient, certificatePEM); err != nil {
		md := bmcClient.GetMetadata()
		logger.Info("failed to perform action", "providersAttempted", md.ProvidersAttempted, "action", task.Spec.Task)
		// Set Task Condition Failed True
		task.SetCondition(bmc.TaskFailed, bmc.ConditionTrue, bmc.WithTaskConditionMessage(err.Error()))
		patchErr := r.patchStatus(ctx, task, taskPatch)
		if patchErr != nil {
			return ctrl.Result{}, utilerrors.NewAggregate([]error{patchErr, err})
		}

		return ctrl.Result{}, err
	}

	if err := r.patchStatus(ctx, task, taskPatch); err != nil {
		return ctrl.Result{}, err
	}

	return ctrl.Result{}, nil
}

// runTask executes the defined Task in a Task. certificatePEM is the certificate a Secure Boot
// certificateImport action imports, already resolved by the caller.
func (r *TaskReconciler) runTask(ctx context.Context, logger logr.Logger, task bmc.Action, bmcClient *bmclib.Client, certificatePEM string) error {
	if task.PowerAction == nil && task.OneTimeBootDeviceAction != nil { //nolint:staticcheck // oneTimeBootDeviceAction is deprecated but still supported for backward compatibility. We will remove in a future release.
		// OneTimeBootDeviceAction currently sets the first boot device from Devices.
		// setPersistent is false.
		if len(task.OneTimeBootDeviceAction.Devices) == 0 { //nolint:staticcheck // oneTimeBootDeviceAction is deprecated but still supported for backward compatibility. We will remove in a future release.
			return errors.New("failed to perform OneTimeBootDeviceAction: no boot device specified")
		}
		ok, err := bmcClient.SetBootDevice(ctx, string(task.OneTimeBootDeviceAction.Devices[0]), false, task.OneTimeBootDeviceAction.EFIBoot) //nolint:staticcheck // oneTimeBootDeviceAction is deprecated but still supported for backward compatibility. We will remove in a future release.
		if err != nil {
			return fmt.Errorf("failed to perform OneTimeBootDeviceAction: %w", err)
		}
		md := bmcClient.GetMetadata()
		logger.Info("one time boot device set successfully", "notice", "oneTimeBootDeviceAction is deprecated and will be remove in a future release. Please use bootDevice instead.", "providersAttempted", md.ProvidersAttempted, "successfulProvider", md.SuccessfulProvider, "ok", ok)

		return nil
	}

	return runOperation(ctx, logger, actionOperation(task), bmcClient, certificatePEM)
}

// actionOperation returns the Job operation that performs a v1alpha1 action, other
// than the deprecated oneTimeBootDeviceAction. An action sets one field; should it
// set several, the first one in this order is the one a Task has always run. A boot device
// that is not efiBoot is booted with BIOS, as a Task always did: a Task has no Hardware
// whose firmware could say otherwise. A power action "status" has no operation.
func actionOperation(a bmc.Action) bmcv2.Operation {
	first := func(a bmc.Action) bmcv2.Operation {
		if ops := bmc.ActionsToV1Alpha2Operations([]bmc.Action{a}); len(ops) > 0 {
			return ops[0]
		}
		return bmcv2.Operation{}
	}
	switch {
	case a.PowerAction != nil:
		return first(bmc.Action{PowerAction: a.PowerAction})
	case a.BootDevice != nil:
		op := first(bmc.Action{BootDevice: a.BootDevice})
		if op.BootDevice != nil && !a.BootDevice.EFIBoot {
			op.BootDevice.Mode = bmcv2.BootDeviceModeBIOS
		}
		return op
	case a.VirtualMediaAction != nil:
		return first(bmc.Action{VirtualMediaAction: a.VirtualMediaAction})
	case a.NetworkBootConfig != nil:
		return first(bmc.Action{NetworkBootConfig: a.NetworkBootConfig})
	case a.SecureBoot != nil:
		return bmcv2.Operation{SecureBoot: bmc.SecureBootToV1Alpha2(a.SecureBoot)}
	default:
		return bmcv2.Operation{}
	}
}

// checkTaskStatus checks if Task action completed.
// This is currently limited only to a few PowerAction types.
func (r *TaskReconciler) checkTaskStatus(ctx context.Context, log logr.Logger, task bmc.Action, bmcClient *bmclib.Client) (ctrl.Result, error) {
	done, err := operationDone(ctx, log, actionOperation(task), bmcClient)
	if err != nil {
		return ctrl.Result{}, err
	}
	if !done {
		log.Info("requeuing task", "requeueAfter", powerActionRequeueAfter)
		return ctrl.Result{RequeueAfter: powerActionRequeueAfter}, nil
	}

	return ctrl.Result{}, nil
}

// patchStatus patches the specified patch on the Task.
func (r *TaskReconciler) patchStatus(ctx context.Context, task *bmc.Task, patch client.Patch) error {
	if err := client.IgnoreNotFound(r.client.Status().Patch(ctx, task, patch)); err != nil {
		return fmt.Errorf("failed to patch Task %s/%s status: %w", task.Namespace, task.Name, err)
	}

	return nil
}

// SetupWithManager sets up the controller with the Manager.
func (r *TaskReconciler) SetupWithManager(mgr ctrl.Manager, opts ctrlcontroller.Options) error {
	return ctrl.NewControllerManagedBy(mgr).
		WithOptions(opts).
		For(&bmc.Task{}).
		Complete(r)
}
