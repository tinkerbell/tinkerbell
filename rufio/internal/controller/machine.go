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
	"fmt"
	"time"

	bmclib "github.com/bmc-toolbox/bmclib/v2"
	"github.com/go-logr/logr"
	"github.com/tinkerbell/tinkerbell/api/conversion"
	"github.com/tinkerbell/tinkerbell/api/v1alpha1/bmc"
	v1alpha2 "github.com/tinkerbell/tinkerbell/api/v1alpha2/tinkerbell"
	bmcv2 "github.com/tinkerbell/tinkerbell/api/v1alpha2/tinkerbell/bmc"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	utilerrors "k8s.io/apimachinery/pkg/util/errors"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	ctrlcontroller "sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

// MachineReconciler reconciles a Machine object.
type MachineReconciler struct {
	bmcPoller
}

const (
	// machineRequeueInterval is the interval at which the machine's power state is reconciled.
	// This should only be used when the power state was successfully retrieved.
	machineRequeueInterval = 3 * time.Minute
)

// NewMachineReconciler returns a new MachineReconciler. inventoryCollectionEnabled
// is a fleet-wide kill switch for BMC inventory collection; individual Hardware
// objects can additionally opt out via disableOutOfBandInventoryAnnotation.
func NewMachineReconciler(c client.Client, recorder events.EventRecorder, bmcClient ClientFunc, powerCheckInterval, inventoryRefreshInterval time.Duration, inventoryCollectionEnabled bool) *MachineReconciler {
	return &MachineReconciler{bmcPoller: newBMCPoller(c, recorder, bmcClient, powerCheckInterval, inventoryRefreshInterval, inventoryCollectionEnabled)}
}

func ternary[T any](condition bool, valueIfTrue, valueIfFalse T) T {
	if condition {
		return valueIfTrue
	}
	return valueIfFalse
}

//+kubebuilder:rbac:groups=bmc.tinkerbell.org,resources=machines,verbs=get;list;watch;create;update;patch;delete
//+kubebuilder:rbac:groups=bmc.tinkerbell.org,resources=machines/status,verbs=get;update;patch
//+kubebuilder:rbac:groups=bmc.tinkerbell.org,resources=machines/finalizers,verbs=update
//+kubebuilder:rbac:groups="",resources=secrets;,verbs=get;list;watch
//+kubebuilder:rbac:groups=events.k8s.io,resources=events,verbs=create;patch;update
//+kubebuilder:rbac:groups=tinkerbell.org,resources=hardware,verbs=get;list;watch
//+kubebuilder:rbac:groups=tinkerbell.org,resources=hardware/status,verbs=get;update;patch

// Reconcile reports on the state of a Machine. It does not change the state of the Machine in any way.
// Updates the Power status and conditions accordingly.
func (r *MachineReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	logger := ctrl.LoggerFrom(ctx).WithName("controllers/Machine")
	logger.Info("reconciling machine")

	// Fetch the Machine object
	machine := &bmc.Machine{}
	if err := r.client.Get(ctx, req.NamespacedName, machine); err != nil {
		if apierrors.IsNotFound(err) {
			return ctrl.Result{}, nil
		}

		logger.Error(err, "failed to get Machine from KubeAPI")
		return ctrl.Result{}, err
	}

	// Deletion is a noop.
	if !machine.DeletionTimestamp.IsZero() {
		return ctrl.Result{}, nil
	}

	// Create a patch from the initial Machine object
	// Patch is used to update Status after reconciliation
	machinePatch := client.MergeFrom(machine.DeepCopy())

	return r.doReconcile(ctx, machine, machinePatch, logger)
}

// connectionOf returns the connection of a bmc Machine in its v1alpha2 form, the one Rufio connects
// with: the connection the Machine's custom conversion puts in the spec.bmc of a Hardware. A Secret
// the connection names without a namespace is in the Machine's.
func connectionOf(m *bmc.Machine) (*bmcv2.Connection, error) {
	out := &v1alpha2.HardwareBMC{}
	if err := bmc.Convert_v1alpha1_Machine_To_v1alpha2_HardwareBMC(m, out, nil); err != nil {
		return nil, err
	}
	return &out.Connection, nil
}

func (r *MachineReconciler) doReconcile(ctx context.Context, bm *bmc.Machine, bmPatch client.Patch, logger logr.Logger) (ctrl.Result, error) {
	conn, err := connectionOf(bm)
	if err != nil {
		// The Machine itself has to change before this can succeed, so the status says why and the
		// Machine is not retried: what an earlier reconcile reported about the BMC no longer holds.
		err = fmt.Errorf("machine %s/%s connection: %w", bm.Namespace, bm.Name, err)
		bm.SetCondition(bmc.Contactable, bmc.ConditionFalse, bmc.WithMachineConditionMessage(err.Error()))
		bm.Status.Power = bmc.Unknown
		if patchErr := r.patchStatus(ctx, bm, bmPatch); patchErr != nil {
			return ctrl.Result{}, utilerrors.NewAggregate([]error{patchErr, err})
		}
		return ctrl.Result{}, reconcile.TerminalError(err)
	}
	// Requeue if error fetching secret
	creds, err := resolveCredentials(ctx, r.client, bm.Namespace, conn)
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("resolving Machine %s/%s SecretReference: %w", bm.Namespace, bm.Name, err)
	}

	// Initializing BMC Client and Open the connection.
	bmcClient, err := r.bmcClient(ctx, logger, conn, creds)
	if err != nil {
		logger.Error(err, "BMC connection failed", "host", bm.Spec.Connection.Host)
		bm.SetCondition(bmc.Contactable, bmc.ConditionFalse, bmc.WithMachineConditionMessage(err.Error()))
		bm.Status.Power = bmc.Unknown
		if patchErr := r.patchStatus(ctx, bm, bmPatch); patchErr != nil {
			return ctrl.Result{}, utilerrors.NewAggregate([]error{patchErr, err})
		}

		// requeue as bmc connections can be transient.
		return ctrl.Result{RequeueAfter: r.powerCheckInterval}, nil
	}

	defer closeBMC(ctx, logger.WithValues("host", bm.Spec.Connection.Host), bmcClient)

	contactable := bmc.ConditionTrue
	conditionMsg := bmc.WithMachineConditionMessage("")
	multiErr := []error{}
	pErr := r.updatePowerState(ctx, bm, bmcClient)
	if pErr != nil {
		logger.Error(pErr, "failed to get Machine power state", "host", bm.Spec.Connection.Host)
		contactable = bmc.ConditionFalse
		conditionMsg = bmc.WithMachineConditionMessage(pErr.Error())
		multiErr = append(multiErr, pErr)
	}

	// Set condition.
	bm.SetCondition(bmc.Contactable, contactable, conditionMsg)

	// Collect and store BMC inventory on the linked Hardware, if any and if due.
	// Reuses the bmcClient connection already open above — no second BMC
	// connection. This is independent of Machine's own status/condition and never
	// affects this reconcile's ctrl.Result or aggregated error.
	r.reconcileInventoryIfDue(ctx, logger, bmcClient, bm)

	// Patch the status after each reconciliation
	if err := r.patchStatus(ctx, bm, bmPatch); err != nil {
		multiErr = append(multiErr, err)
		return ctrl.Result{}, utilerrors.NewAggregate(multiErr)
	}

	return ctrl.Result{RequeueAfter: r.powerCheckInterval}, nil
}

// updatePowerState gets the current power state of the machine.
func (r *MachineReconciler) updatePowerState(ctx context.Context, bm *bmc.Machine, bmcClient *bmclib.Client) error {
	state, err := r.power(ctx, bmcClient, bm)
	bm.Status.Power = state.machineStatus()

	return err
}

// reconcileInventoryIfDue collects BMC inventory when it's due (see
// dueForInventoryRefresh) and writes it to the linked Hardware's status: the
// Hardware whose v1alpha1 bmcRef names the Machine. A linked Hardware that has a
// BMC connection of its own (not one translated from this Machine) is skipped:
// the Hardware controller polls that connection and collects its inventory.
// Failures are logged and evented but never block Machine reconciliation —
// Hardware and Machine are reconciled independently. A BMC without any
// inventory-capable provider (e.g. IPMI-only) is not a failure: reconcileInventory
// records the attempt without an event, so it is retried once per refresh interval.
func (r *MachineReconciler) reconcileInventoryIfDue(ctx context.Context, logger logr.Logger, bmcClient *bmclib.Client, bm *bmc.Machine) {
	if !r.inventoryCollectionEnabled {
		return
	}
	hw, err := findLinkedHardware(ctx, r.client, bm.Namespace, bm.Name)
	if err != nil {
		logger.Error(err, "failed to find linked Hardware for inventory refresh")
		r.recorder.Eventf(bm, nil, corev1.EventTypeWarning, "HardwareLookupFailed", "FindLinkedHardware", "find linked Hardware: %v", err)
		return
	}
	if hw == nil || hasOwnBMCConnection(hw) || !r.inventoryDue(hw, bm) {
		return
	}
	r.collectInventory(ctx, logger.WithValues("host", bm.Spec.Connection.Host), bmcClient, hw, bm)
}

// hasOwnBMCConnection reports whether hw has a BMC connection that Rufio polls
// through the Hardware itself: one that was not translated from a bmc Machine.
func hasOwnBMCConnection(hw *v1alpha2.Hardware) bool {
	return hasBMCConnection(hw) && hw.Annotations[conversion.AnnotationMachine] == ""
}

// patchStatus patches the specifies patch on the Machine.
func (r *MachineReconciler) patchStatus(ctx context.Context, bm *bmc.Machine, patch client.Patch) error {
	if err := r.client.Status().Patch(ctx, bm, patch); err != nil {
		return fmt.Errorf("failed to patch Machine %s/%s status: %w", bm.Namespace, bm.Name, err)
	}

	return nil
}

// SetupWithManager sets up the controller with the Manager. The Hardware field
// index it uses to find a Machine's Hardware is registered by
// Reconciler.SetupWithManager, as the Hardware controllers need it too.
func (r *MachineReconciler) SetupWithManager(_ context.Context, mgr ctrl.Manager, opts ctrlcontroller.Options) error {
	return ctrl.NewControllerManagedBy(mgr).
		WithOptions(opts).
		For(&bmc.Machine{}, builder.WithPredicates(machineEventFilter())).
		Complete(r)
}

// machineEventFilter reconciles a Machine update only when the spec or the annotations
// changed. Rufio writes the status itself, so reconciling on a status change would contact
// the BMC again right after Rufio checked it. When several providers fail, their errors can
// come back in a different order each time. That can change the status on every attempt, and
// Rufio would then contact a failing BMC back to back. Annotation changes reconcile because
// the refresh-inventory annotation requests a collection.
func machineEventFilter() predicate.Predicate {
	return predicate.Or(predicate.GenerationChangedPredicate{}, predicate.AnnotationChangedPredicate{})
}
