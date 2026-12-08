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

	"github.com/avast/retry-go/v4"
	bmclib "github.com/bmc-toolbox/bmclib/v2"
	"github.com/bmc-toolbox/bmclib/v2/providers/rpc"
	"github.com/go-logr/logr"
	"github.com/tinkerbell/tinkerbell/api/v1alpha1/bmc"
	tinkerbell "github.com/tinkerbell/tinkerbell/api/v1alpha1/tinkerbell"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	utilerrors "k8s.io/apimachinery/pkg/util/errors"
	"k8s.io/client-go/tools/events"
	"k8s.io/client-go/util/workqueue"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	ctrlcontroller "sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

// MachineReconciler reconciles a Machine object.
type MachineReconciler struct {
	client                     client.Client
	recorder                   events.EventRecorder
	bmcClient                  ClientFunc
	powerCheckInterval         time.Duration
	inventoryRefreshInterval   time.Duration
	inventoryCollectionEnabled bool
	// retryTimer, if set, replaces the timer that clearRefreshInventoryAnnotation's retries wait
	// on, so tests don't sleep.
	retryTimer retry.Timer
}

const (
	// machineRequeueInterval is the interval at which the machine's power state is reconciled.
	// This should only be used when the power state was successfully retrieved.
	machineRequeueInterval = 3 * time.Minute

	// machineRetryBaseDelay is how long Rufio waits before it first retries a Machine whose
	// BMC it failed to contact. A failed attempt can hold a reconcile worker for the whole
	// BMC connect timeout, and failed logins can lock a BMC account, so the first retries
	// aren't made any sooner than this, unless the power check interval is shorter: a
	// failing BMC is then retried at the interval, as a healthy one is checked.
	machineRetryBaseDelay = time.Minute
)

// NewMachineReconciler returns a new MachineReconciler. inventoryCollectionEnabled
// is a fleet-wide kill switch for BMC inventory collection; individual Hardware
// objects can additionally opt out via disableOutOfBandInventoryAnnotation.
func NewMachineReconciler(c client.Client, recorder events.EventRecorder, bmcClient ClientFunc, powerCheckInterval, inventoryRefreshInterval time.Duration, inventoryCollectionEnabled bool) *MachineReconciler {
	return &MachineReconciler{
		client:                     c,
		recorder:                   recorder,
		bmcClient:                  bmcClient,
		powerCheckInterval:         ternary(powerCheckInterval > 0, powerCheckInterval, machineRequeueInterval),
		inventoryRefreshInterval:   ternary(inventoryRefreshInterval > 0, inventoryRefreshInterval, defaultInventoryRefreshInterval),
		inventoryCollectionEnabled: inventoryCollectionEnabled,
	}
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

func (r *MachineReconciler) doReconcile(ctx context.Context, bm *bmc.Machine, bmPatch client.Patch, logger logr.Logger) (ctrl.Result, error) {
	var username, password string
	opts := &BMCOptions{
		ProviderOptions: bm.Spec.Connection.ProviderOptions,
		InsecureTLS:     bm.Spec.Connection.InsecureTLS,
	}
	if bm.Spec.Connection.ProviderOptions != nil && bm.Spec.Connection.ProviderOptions.RPC != nil {
		opts.ProviderOptions = bm.Spec.Connection.ProviderOptions
		if bm.Spec.Connection.ProviderOptions.RPC.HMAC != nil && len(bm.Spec.Connection.ProviderOptions.RPC.HMAC.Secrets) > 0 {
			se, err := retrieveHMACSecrets(ctx, r.client, bm.Spec.Connection.ProviderOptions.RPC.HMAC.Secrets, bm.Namespace)
			if err != nil {
				return ctrl.Result{}, fmt.Errorf("unable to get hmac secrets: %w", err)
			}
			opts.rpcSecrets = se
		}
	} else {
		// Fetching username, password from SecretReference
		// Requeue if error fetching secret
		var err error
		username, password, err = resolveAuthSecretRef(ctx, r.client, bm.Spec.Connection.AuthSecretRef, bm.Namespace)
		if err != nil {
			return ctrl.Result{}, fmt.Errorf("resolving Machine %s/%s SecretReference: %w", bm.Namespace, bm.Name, err)
		}
	}

	// Initializing BMC Client and Open the connection.
	bmcClient, err := r.bmcClient(ctx, logger, bm.Spec.Connection.Host, username, password, opts)
	if err != nil {
		bm.SetCondition(bmc.Contactable, bmc.ConditionFalse, bmc.WithMachineConditionMessage(err.Error()))
		bm.Status.Power = bmc.Unknown
		err = fmt.Errorf("BMC connection to %s failed: %w", bm.Spec.Connection.Host, err)
		if patchErr := r.patchStatus(ctx, bm, bmPatch); patchErr != nil {
			return ctrl.Result{}, utilerrors.NewAggregate([]error{patchErr, err})
		}

		// BMC connections can fail transiently. Returning the error retries the Machine with
		// backoff instead of waiting a full power check interval.
		return ctrl.Result{}, err
	}

	// Close BMC connection after reconciliation
	defer func() {
		if err := bmcClient.Close(ctx); err != nil {
			md := bmcClient.GetMetadata()
			logger.Error(err, "BMC close connection failed", "host", bm.Spec.Connection.Host, "providersAttempted", md.ProvidersAttempted)

			return
		}
		md := bmcClient.GetMetadata()
		logger.Info("BMC connection closed", "host", bm.Spec.Connection.Host, "successfulCloseConns", md.SuccessfulCloseConns, "providersAttempted", md.ProvidersAttempted, "successfulProvider", md.SuccessfulProvider)
	}()

	contactable := bmc.ConditionTrue
	conditionMsg := bmc.WithMachineConditionMessage("")
	multiErr := []error{}
	pErr := r.updatePowerState(ctx, bm, bmcClient)
	if pErr != nil {
		contactable = bmc.ConditionFalse
		conditionMsg = bmc.WithMachineConditionMessage(pErr.Error())
		multiErr = append(multiErr, fmt.Errorf("BMC %s: %w", bm.Spec.Connection.Host, pErr))
	}

	// Set condition.
	bm.SetCondition(bmc.Contactable, contactable, conditionMsg)

	// Collect and store BMC inventory on the linked Hardware, if any and if due.
	// Reuses the bmcClient connection already open above — no second BMC
	// connection. This is independent of Machine's own status/condition and never
	// affects this reconcile's ctrl.Result or aggregated error. It's skipped when the
	// power state read failed: the Machine is then retried with backoff, and a failed
	// collection leaves the inventory due, so each retry would query the BMC again.
	if pErr == nil {
		r.reconcileInventoryIfDue(ctx, logger, bmcClient, bm)
	}

	// Patch the status after each reconciliation
	if err := r.patchStatus(ctx, bm, bmPatch); err != nil {
		multiErr = append(multiErr, err)
	}

	// An error, including a failed power state read, retries the Machine with backoff.
	if len(multiErr) > 0 {
		return ctrl.Result{}, utilerrors.NewAggregate(multiErr)
	}

	return ctrl.Result{RequeueAfter: r.powerCheckInterval}, nil
}

// updatePowerState gets the current power state of the machine.
func (r *MachineReconciler) updatePowerState(ctx context.Context, bm *bmc.Machine, bmcClient *bmclib.Client) error {
	rawState, err := bmcClient.GetPowerState(ctx)
	if err != nil {
		bm.Status.Power = bmc.Unknown
		r.recorder.Eventf(bm, nil, corev1.EventTypeWarning, "GetPowerStateFailed", "GetPowerState", "get power state: %v", err)
		return fmt.Errorf("get power state: %w", err)
	}

	bm.Status.Power = toPowerState(rawState)

	return nil
}

// reconcileInventoryIfDue collects BMC inventory when it's due (see
// dueForInventoryRefresh) and writes it to the linked Hardware's status.
// Failures are logged and evented but never block Machine reconciliation —
// Hardware and Machine are reconciled independently. A BMC without any
// inventory-capable provider (e.g. IPMI-only) is not a failure: reconcileInventory
// records the attempt without an event, so it is retried once per refresh interval.
func (r *MachineReconciler) reconcileInventoryIfDue(ctx context.Context, logger logr.Logger, bmcClient *bmclib.Client, bm *bmc.Machine) {
	if !r.inventoryCollectionEnabled {
		return
	}
	hw, err := r.findLinkedHardware(ctx, bm)
	if err != nil {
		logger.Error(err, "failed to find linked Hardware for inventory refresh")
		r.recorder.Eventf(bm, nil, corev1.EventTypeWarning, "HardwareLookupFailed", "FindLinkedHardware", "find linked Hardware: %v", err)
		return
	}
	if hw == nil || hw.Annotations[disableOutOfBandInventoryAnnotation] == trueString || !dueForInventoryRefresh(hw, bm, r.inventoryRefreshInterval) {
		return
	}
	if err := r.reconcileInventory(ctx, logger, bmcClient, hw); err != nil {
		logger.Error(err, "BMC inventory collection failed", "host", bm.Spec.Connection.Host)
		r.recorder.Eventf(bm, nil, corev1.EventTypeWarning, "InventoryUnreachable", "GetInventory", "get BMC inventory: %v", err)
		return
	}
	r.clearRefreshInventoryAnnotation(ctx, logger, bm)
}

// patchStatus patches the specifies patch on the Machine.
func (r *MachineReconciler) patchStatus(ctx context.Context, bm *bmc.Machine, patch client.Patch) error {
	if err := r.client.Status().Patch(ctx, bm, patch); err != nil {
		return fmt.Errorf("failed to patch Machine %s/%s status: %w", bm.Namespace, bm.Name, err)
	}

	return nil
}

func retrieveHMACSecrets(ctx context.Context, c client.Client, hmacSecrets bmc.HMACSecrets, namespace string) (rpc.Secrets, error) {
	sec := rpc.Secrets{}
	for k, v := range hmacSecrets {
		for _, s := range v {
			secret := &corev1.Secret{}
			key := secretKey(s, namespace)

			if err := c.Get(ctx, key, secret); err != nil {
				if apierrors.IsNotFound(err) {
					return nil, fmt.Errorf("secret %s not found: %w", key, err)
				}

				return nil, fmt.Errorf("failed to retrieve secret %s : %w", s, err)
			}

			sec[rpc.Algorithm(k)] = append(sec[rpc.Algorithm(k)], string(secret.Data["secret"]))
		}
	}

	return sec, nil
}

// SetupWithManager sets up the controller with the Manager. When inventory
// collection is disabled fleet-wide, the Hardware field index is skipped
// entirely, so a disabled Machine controller doesn't pay for a Hardware
// watch/cache it will never use.
func (r *MachineReconciler) SetupWithManager(ctx context.Context, mgr ctrl.Manager, opts ctrlcontroller.Options) error {
	if r.inventoryCollectionEnabled {
		if err := mgr.GetFieldIndexer().IndexField(
			ctx,
			&tinkerbell.Hardware{},
			hardwareBMCRefIndexKey,
			hardwareBMCRefIndexFunc,
		); err != nil {
			return err
		}
	}

	return ctrl.NewControllerManagedBy(mgr).
		WithOptions(r.controllerOptions(opts)).
		For(&bmc.Machine{}, builder.WithPredicates(machineEventFilter())).
		Complete(r)
}

// machineEventFilter skips Machine updates that change only the status. Rufio writes the
// status itself, and the BMC connection error it records can differ on every attempt, for
// example when several providers fail in a different order. Without the filter, each
// failed attempt's status write would reconcile the Machine again at once, bypassing the
// rate limiter. Annotation changes still reconcile, because the refresh-inventory
// annotation requests a collection.
func machineEventFilter() predicate.Predicate {
	return predicate.Or(predicate.GenerationChangedPredicate{}, predicate.AnnotationChangedPredicate{})
}

// controllerOptions returns opts with the Machine controller's own rate limiter, replacing
// any limiter in opts. The caller shares opts with the Job and Task controllers, so the
// limiter is set here: a limiter counts failures by namespace and name, and a shared one
// would mix up a Machine's failures with those of a Job or Task of the same name.
func (r *MachineReconciler) controllerOptions(opts ctrlcontroller.Options) ctrlcontroller.Options {
	opts.RateLimiter = newMachineRateLimiter(r.powerCheckInterval)

	return opts
}

// newMachineRateLimiter returns the rate limiter for retrying a Machine whose BMC can't be
// contacted. The first retry waits machineRetryBaseDelay, and each further failure doubles
// the wait, up to maxDelay. controller-runtime's default limiter starts at 5ms, so it
// retries a failing BMC back to back, about a dozen times in its first minute and a half,
// and caps at about 16 minutes, which is unrelated to how often Rufio checks a BMC.
// Capping at the power check interval means Rufio never checks a failing BMC less often
// than a healthy one.
func newMachineRateLimiter(maxDelay time.Duration) workqueue.TypedRateLimiter[reconcile.Request] {
	return workqueue.NewTypedItemExponentialFailureRateLimiter[reconcile.Request](machineRetryBaseDelay, maxDelay)
}
