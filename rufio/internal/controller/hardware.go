package controller

import (
	"context"
	"fmt"
	"strings"
	"time"

	bmclib "github.com/bmc-toolbox/bmclib/v2"
	"github.com/go-logr/logr"
	"github.com/tinkerbell/tinkerbell/api/conversion"
	bmcv1 "github.com/tinkerbell/tinkerbell/api/v1alpha1/bmc"
	v1alpha2 "github.com/tinkerbell/tinkerbell/api/v1alpha2/tinkerbell"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	ctrlcontroller "sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

// HardwareReconciler reports on the BMC of v1alpha2 Hardware, in the Hardware's
// status: whether the BMC can be reached (condition Contactable), the power
// state (condition PowerState) and the out-of-band inventory
// (status.attributes.outOfBand). It does not change the state of the machine.
//
// It polls the BMC of Hardware that has a BMC connection of its own, like the
// Machine controller polls a bmc Machine. A connection translated from a bmc
// Machine (annotation conversion.AnnotationMachine) is not polled a second
// time while the Machine is there: the Machine controller polls the Machine,
// and this controller copies the Machine's state into the Hardware conditions.
// The Machine is deleted once its connection is in the Hardware (see
// MachineMigrationReconciler), and the Hardware is polled from then on.
//
// Where the bmc Machine kind is not installed there is no Machine to poll, and no connection follows
// one: every connection is polled as the Hardware's own.
type HardwareReconciler struct {
	bmcPoller
	nowFunc func() time.Time
	// machines says whether the bmc Machine kind is installed.
	machines bool
}

// NewHardwareReconciler returns a new HardwareReconciler. Its intervals and the
// inventory kill switch work as for NewMachineReconciler.
func NewHardwareReconciler(c client.Client, recorder events.EventRecorder, bmcClient ClientFunc, powerCheckInterval, inventoryRefreshInterval time.Duration, inventoryCollectionEnabled bool) *HardwareReconciler {
	return &HardwareReconciler{
		bmcPoller: newBMCPoller(c, recorder, bmcClient, powerCheckInterval, inventoryRefreshInterval, inventoryCollectionEnabled),
		nowFunc:   time.Now,
		machines:  true,
	}
}

//+kubebuilder:rbac:groups=tinkerbell.org,resources=hardware,verbs=get;list;watch;patch
//+kubebuilder:rbac:groups=tinkerbell.org,resources=hardware/status,verbs=get;update;patch
//+kubebuilder:rbac:groups=bmc.tinkerbell.org,resources=machines,verbs=get;list;watch
//+kubebuilder:rbac:groups="",resources=secrets;,verbs=get;list;watch
//+kubebuilder:rbac:groups=events.k8s.io,resources=events,verbs=create;patch;update

// Reconcile reports on the BMC of a Hardware.
func (r *HardwareReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	logger := ctrl.LoggerFrom(ctx).WithName("controllers/Hardware").WithValues("hardware", req.NamespacedName)

	hw := &v1alpha2.Hardware{}
	if err := r.client.Get(ctx, req.NamespacedName, hw); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if !hw.DeletionTimestamp.IsZero() {
		return ctrl.Result{}, nil
	}

	before := hw.DeepCopy()
	var (
		conditions = hw.Status.Conditions
		result     ctrl.Result
		err        error
	)
	// A connection translated from a Machine that is still there shows the Machine's state. Once the
	// Machine is gone, replaced by this connection, the connection is the Hardware's own.
	followsMachine := false
	if r.machines && hw.Annotations[conversion.AnnotationMachine] != "" {
		conditions, followsMachine, err = r.machineConditions(ctx, hw)
	}
	switch {
	case followsMachine || err != nil:
	case hasBMCConnection(hw):
		conditions, result, err = r.poll(ctx, logger, hw)
	default:
		conditions = withoutBMCConditions(conditions)
	}

	if patchErr := r.patchConditions(ctx, before, conditions); patchErr != nil {
		if err != nil {
			logger.Error(err, "reconciling the Hardware BMC failed and its conditions could not be recorded")
		}
		return ctrl.Result{}, patchErr
	}

	return result, err
}

// poll connects to the BMC of hw, which has a connection of its own, reads its
// power state and, when due, its inventory. It returns the resulting conditions.
func (r *HardwareReconciler) poll(ctx context.Context, logger logr.Logger, hw *v1alpha2.Hardware) ([]metav1.Condition, ctrl.Result, error) {
	conditions := append([]metav1.Condition(nil), hw.Status.Conditions...)
	conn := &hw.Spec.BMC.Connection
	logger = logger.WithValues("host", conn.Host)

	creds, err := resolveCredentials(ctx, r.client, hw.Namespace, conn)
	if err != nil {
		// Requeue: the Secret may not exist yet.
		conditions = r.setCondition(conditions, hw, v1alpha2.HardwareConditionContactable, metav1.ConditionUnknown, v1alpha2.HardwareReasonUnknown, err.Error())
		conditions = r.setCondition(conditions, hw, v1alpha2.HardwareConditionPoweredOn, metav1.ConditionUnknown, v1alpha2.HardwareReasonUnknown, "")
		return conditions, ctrl.Result{}, fmt.Errorf("resolving Hardware %s/%s BMC credentials: %w", hw.Namespace, hw.Name, err)
	}

	bmcClient, err := r.bmcClient(ctx, logger, conn, creds)
	if err != nil {
		logger.Error(err, "BMC connection failed")
		conditions = r.setCondition(conditions, hw, v1alpha2.HardwareConditionContactable, metav1.ConditionFalse, v1alpha2.HardwareReasonUnreachable, err.Error())
		conditions = r.setCondition(conditions, hw, v1alpha2.HardwareConditionPoweredOn, metav1.ConditionUnknown, v1alpha2.HardwareReasonUnknown, "")
		// requeue as bmc connections can be transient.
		return conditions, ctrl.Result{RequeueAfter: r.powerCheckInterval}, nil
	}
	defer closeBMC(ctx, logger, bmcClient)

	state, err := r.power(ctx, bmcClient, hw)
	if err != nil {
		logger.Error(err, "failed to get Hardware power state")
		conditions = r.setCondition(conditions, hw, v1alpha2.HardwareConditionContactable, metav1.ConditionFalse, v1alpha2.HardwareReasonUnreachable, err.Error())
		conditions = r.setCondition(conditions, hw, v1alpha2.HardwareConditionPoweredOn, metav1.ConditionUnknown, v1alpha2.HardwareReasonUnknown, "")
	} else {
		conditions = r.setCondition(conditions, hw, v1alpha2.HardwareConditionContactable, metav1.ConditionTrue, v1alpha2.HardwareReasonReachable, "")
		conditions = r.powerCondition(conditions, hw, state)
	}

	// Collect and store BMC inventory, if due, over the same BMC connection.
	// Failures never affect the conditions or the result.
	r.reconcileInventoryIfDue(ctx, logger, bmcClient, hw)

	return conditions, ctrl.Result{RequeueAfter: r.powerCheckInterval}, nil
}

// reconcileInventoryIfDue collects the inventory of the BMC of hw when it is due
// (see dueForInventoryRefresh) and writes it to its status.
func (r *HardwareReconciler) reconcileInventoryIfDue(ctx context.Context, logger logr.Logger, bmcClient *bmclib.Client, hw *v1alpha2.Hardware) {
	if !r.inventoryDue(hw, hw) {
		return
	}
	r.collectInventory(ctx, logger, bmcClient, hw, hw)
}

// machineConditions returns the conditions of hw, whose connection was
// translated from a bmc Machine, with the state the Machine controller recorded
// for that Machine. It reports false when the Machine is gone: nothing polls it
// any more, and the conditions are those of hw as they are.
func (r *HardwareReconciler) machineConditions(ctx context.Context, hw *v1alpha2.Hardware) ([]metav1.Condition, bool, error) {
	conditions := append([]metav1.Condition(nil), hw.Status.Conditions...)
	machine := hw.Annotations[conversion.AnnotationMachine]
	ns, name, _ := strings.Cut(machine, "/")
	m := &bmcv1.Machine{}
	if err := r.client.Get(ctx, types.NamespacedName{Namespace: ns, Name: name}, m); err != nil {
		if apierrors.IsNotFound(err) {
			return conditions, false, nil
		}
		return conditions, true, fmt.Errorf("failed to get Machine %s: %w", machine, err)
	}

	for _, c := range m.Status.Conditions {
		if c.Type != bmcv1.Contactable {
			continue
		}
		status, reason := metav1.ConditionUnknown, v1alpha2.HardwareReasonUnknown
		switch c.Status {
		case bmcv1.ConditionTrue:
			status, reason = metav1.ConditionTrue, v1alpha2.HardwareReasonReachable
		case bmcv1.ConditionFalse:
			status, reason = metav1.ConditionFalse, v1alpha2.HardwareReasonUnreachable
		}
		conditions = r.setCondition(conditions, hw, v1alpha2.HardwareConditionContactable, status, reason, c.Message)
		// The Machine's own time says when it became so.
		if !c.LastUpdateTime.IsZero() {
			for i := range conditions {
				if conditions[i].Type == v1alpha2.HardwareConditionContactable && conditions[i].Status == status {
					conditions[i].LastTransitionTime = c.LastUpdateTime
				}
			}
		}
	}
	if m.Status.Power != "" {
		conditions = r.powerCondition(conditions, hw, powerStateOfMachine(m.Status.Power))
	}

	return conditions, true, nil
}

// setCondition sets a condition of hw in conditions. Its lastTransitionTime only
// changes with its status, so polling a BMC whose state stays the same does not
// write the Hardware.
func (r *HardwareReconciler) setCondition(conditions []metav1.Condition, hw *v1alpha2.Hardware, t string, s metav1.ConditionStatus, reason, message string) []metav1.Condition {
	c := metav1.Condition{Type: t, Status: s, Reason: reason, Message: message, ObservedGeneration: hw.Generation, LastTransitionTime: metav1.NewTime(r.nowFunc())}
	for i, old := range conditions {
		if old.Type != t {
			continue
		}
		if old.Status == s {
			c.LastTransitionTime = old.LastTransitionTime
		}
		out := append([]metav1.Condition(nil), conditions...)
		out[i] = c
		return out
	}
	return append(conditions, c)
}

// powerCondition sets PoweredOn from the power state the BMC reports.
func (r *HardwareReconciler) powerCondition(conditions []metav1.Condition, hw *v1alpha2.Hardware, p powerState) []metav1.Condition {
	switch p {
	case powerOn:
		return r.setCondition(conditions, hw, v1alpha2.HardwareConditionPoweredOn, metav1.ConditionTrue, v1alpha2.HardwareReasonOn, "")
	case powerOff:
		return r.setCondition(conditions, hw, v1alpha2.HardwareConditionPoweredOn, metav1.ConditionFalse, v1alpha2.HardwareReasonOff, "")
	default:
		return r.setCondition(conditions, hw, v1alpha2.HardwareConditionPoweredOn, metav1.ConditionUnknown, v1alpha2.HardwareReasonUnknown, "")
	}
}

// patchConditions writes conditions to the status of the Hardware read as
// before, if they changed. The patch holds the conditions only: the inventory
// in the same status has its own writer and field manager.
func (r *HardwareReconciler) patchConditions(ctx context.Context, before *v1alpha2.Hardware, conditions []metav1.Condition) error {
	if equality.Semantic.DeepEqual(before.Status.Conditions, conditions) {
		return nil
	}
	hw := before.DeepCopy()
	hw.Status.Conditions = conditions
	if err := r.client.Status().Patch(ctx, hw, client.MergeFrom(before)); err != nil {
		return fmt.Errorf("failed to patch Hardware %s/%s status conditions: %w", hw.Namespace, hw.Name, err)
	}
	return nil
}

// withoutBMCConditions drops the conditions this controller sets, for Hardware
// that no longer has a BMC.
func withoutBMCConditions(conditions []metav1.Condition) []metav1.Condition {
	var out []metav1.Condition
	for _, c := range conditions {
		if c.Type != v1alpha2.HardwareConditionContactable && c.Type != v1alpha2.HardwareConditionPoweredOn {
			out = append(out, c)
		}
	}
	return out
}

// hardwareBMCChanged lets through the Hardware events that change what this
// controller reports: creation, a changed spec.bmc, a connection translated from
// another Machine or no longer translated, and a requested inventory refresh.
// Other changes, to the spec or to the status this and other controllers write,
// must not start another round of BMC calls; polling is paced by the requeue
// interval.
var hardwareBMCChanged = predicate.Funcs{
	UpdateFunc: func(e event.UpdateEvent) bool {
		older, ok := e.ObjectOld.(*v1alpha2.Hardware)
		if !ok {
			return false
		}
		newer, ok := e.ObjectNew.(*v1alpha2.Hardware)
		if !ok {
			return false
		}
		return !equality.Semantic.DeepEqual(older.Spec.BMC, newer.Spec.BMC) ||
			older.Annotations[conversion.AnnotationMachine] != newer.Annotations[conversion.AnnotationMachine] ||
			(newer.Annotations[refreshInventoryAnnotation] == trueString && older.Annotations[refreshInventoryAnnotation] != trueString)
	},
	DeleteFunc: func(event.DeleteEvent) bool { return false },
}

// SetupWithManager sets up the controller with the Manager. It needs the
// hardwareMachineIndexKey index. machines says whether the bmc Machine kind is
// installed, and with it the Machines to show the state of.
func (r *HardwareReconciler) SetupWithManager(mgr ctrl.Manager, opts ctrlcontroller.Options, machines bool) error {
	r.machines = machines
	b := ctrl.NewControllerManagedBy(mgr).
		Named("hardware").
		WithOptions(opts).
		For(&v1alpha2.Hardware{}, builder.WithPredicates(hardwareBMCChanged))
	if machines {
		b = b.Watches(&bmcv1.Machine{}, handler.EnqueueRequestsFromMapFunc(r.translatedHardware))
	}
	return b.Complete(r)
}

// translatedHardware maps a Machine to the Hardware whose connection was
// translated from it, which show its state.
func (r *HardwareReconciler) translatedHardware(ctx context.Context, m client.Object) []reconcile.Request {
	return hardwareOfMachine(ctx, r.client, m, false)
}
