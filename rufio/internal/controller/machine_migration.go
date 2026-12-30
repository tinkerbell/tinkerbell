package controller

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/go-logr/logr"
	"github.com/tinkerbell/tinkerbell/api/conversion"
	bmcv1 "github.com/tinkerbell/tinkerbell/api/v1alpha1/bmc"
	v1alpha1 "github.com/tinkerbell/tinkerbell/api/v1alpha1/tinkerbell"
	v1alpha2 "github.com/tinkerbell/tinkerbell/api/v1alpha2/tinkerbell"
	"github.com/tinkerbell/tinkerbell/api/v1alpha2/tinkerbell/bmc"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	ctrlcontroller "sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

const (
	// machineHardwareGrace is how long a bmc Machine that no Hardware refers to is left alone before it
	// gets a Hardware of its own. A Machine and the Hardware that refers to it are usually created
	// together, the Machine first.
	machineHardwareGrace = time.Minute

	// reasonNotMigrated is the reason of the Warning event of an object that was not replaced.
	reasonNotMigrated = "TranslationFailed"
)

// MachineMigrationReconciler deletes the bmc Machines that the BMC connection of a Hardware replaced.
//
// v1alpha2 has no bmc Machine: a Hardware holds the connection to its BMC in spec.bmc. The
// HardwareMigrationReconciler writes the connection of a Machine to the Hardware whose v1alpha1 bmcRef
// names it. This controller finishes the move. For each Machine it:
//
//   - finds the Hardware whose bmcRef names it. A Machine that no Hardware names gets one, of its own
//     name, that holds its connection and nothing else: a BMC that Jobs can still be run against;
//   - waits until each of those Hardware holds the connection of the Machine as it is, or a
//     connection of its own, which a user set and which the Machine never replaces;
//   - deletes the Machine, unless it changed since it was read.
//
// The Hardware keep the annotation that names the Machine. What still names the Machine, a Job created
// through v1alpha1, runs against the connection of that Hardware (see JobReconciler). A Machine that
// is created again, by the manifest it came from, replaces that connection and is deleted again.
//
// A Machine that cannot be moved stays, with the reason in its conversion.AnnotationTranslation
// annotation and in a Warning event.
type MachineMigrationReconciler struct {
	client   client.Client
	recorder events.EventRecorder
	nowFunc  func() time.Time
}

// NewMachineMigrationReconciler returns a new MachineMigrationReconciler.
func NewMachineMigrationReconciler(c client.Client, recorder events.EventRecorder) *MachineMigrationReconciler {
	return &MachineMigrationReconciler{client: c, recorder: recorder, nowFunc: time.Now}
}

//+kubebuilder:rbac:groups=bmc.tinkerbell.org,resources=machines,verbs=get;list;watch;patch;delete
//+kubebuilder:rbac:groups=tinkerbell.org,resources=hardware,verbs=get;list;watch;create
//+kubebuilder:rbac:groups=events.k8s.io,resources=events,verbs=create;patch;update

// Reconcile deletes a bmc Machine once the Hardware that name it hold its connection.
func (r *MachineMigrationReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	logger := ctrl.LoggerFrom(ctx).WithName("controllers/MachineMigration").WithValues("machine", req.NamespacedName)

	m := &bmcv1.Machine{}
	if err := r.client.Get(ctx, req.NamespacedName, m); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if !m.DeletionTimestamp.IsZero() {
		return ctrl.Result{}, nil
	}

	conn, err := connectionOf(m)
	if err != nil {
		// Nothing changes until the Machine does.
		return ctrl.Result{}, r.keep(ctx, logger, m, fmt.Sprintf("its connection has no v1alpha2 form: %v", err))
	}

	key := m.Namespace + "/" + m.Name
	list := &v1alpha2.HardwareList{}
	if err := r.client.List(ctx, list, client.InNamespace(m.Namespace), client.MatchingFields{hardwareBMCRefIndexKey: m.Name}); err != nil {
		return ctrl.Result{}, fmt.Errorf("listing the Hardware that refer to Machine %s: %w", key, err)
	}
	var named, waiting []string
	for i := range list.Items {
		hw := &list.Items[i]
		if bmcRefMachine(hw) != key || !hw.DeletionTimestamp.IsZero() {
			continue
		}
		named = append(named, hw.Name)
		if !holdsConnection(hw, key, conn) {
			waiting = append(waiting, hw.Name)
		}
	}

	if len(named) == 0 {
		if left := machineHardwareGrace - r.nowFunc().Sub(m.CreationTimestamp.Time); left > 0 {
			return ctrl.Result{RequeueAfter: left}, nil
		}
		return ctrl.Result{}, r.createHardware(ctx, logger, m, conn)
	}
	if len(waiting) > 0 {
		// The HardwareMigrationReconciler writes the connection, and the Hardware it wrote reconciles the
		// Machine again.
		logger.V(1).Info("waiting for the connection of the bmc Machine to be moved into the Hardware that refer to it", "hardware", waiting)
		return ctrl.Result{}, nil
	}

	if err := r.delete(ctx, m); err != nil {
		if apierrors.IsConflict(err) {
			// The Machine changed since it was read, if only its status: it is read and compared again.
			logger.V(1).Info("the bmc Machine changed while it was being deleted, trying again")
			return ctrl.Result{RequeueAfter: time.Second}, nil
		}
		return ctrl.Result{}, err
	}
	logger.Info("deleted the bmc Machine, replaced by the BMC connection of the Hardware that referred to it", "hardware", named)

	return ctrl.Result{}, nil
}

// holdsConnection reports whether hw no longer needs the Machine machine ("namespace/name"), whose
// connection is conn: it holds that connection, translated from the Machine, or a connection that was
// set on it, which the Machine does not replace.
func holdsConnection(hw *v1alpha2.Hardware, machine string, conn *bmc.Connection) bool {
	if !hasBMCConnection(hw) {
		return false
	}
	switch hw.Annotations[conversion.AnnotationMachine] {
	case "":
		return true
	case machine:
		return equality.Semantic.DeepEqual(&hw.Spec.BMC.Connection, conn)
	default:
		// The connection of another Machine, which the bmcRef named before.
		return false
	}
}

// createHardware gives a Machine that no Hardware refers to a Hardware of its own name: one created
// through v1alpha1 with a bmcRef that names the Machine, and with the connection of the Machine
// already in its spec.bmc. The Hardware reconciles the Machine again, which is then deleted.
func (r *MachineMigrationReconciler) createHardware(ctx context.Context, logger logr.Logger, m *bmcv1.Machine, conn *bmc.Connection) error {
	key := m.Namespace + "/" + m.Name
	existing := &v1alpha2.Hardware{}
	err := r.client.Get(ctx, types.NamespacedName{Namespace: m.Namespace, Name: m.Name}, existing)
	if err == nil {
		return r.keep(ctx, logger, m, fmt.Sprintf("no Hardware refers to it, and Hardware %q, which would hold its connection, already exists and does not refer to it; set the connection in spec.bmc of the Hardware it belongs to and delete the machine", existing.Name))
	}
	if !apierrors.IsNotFound(err) {
		return fmt.Errorf("failed to get Hardware %s: %w", key, err)
	}

	group := bmcv1.GroupVersion.Group
	old := &v1alpha1.Hardware{
		ObjectMeta: metav1.ObjectMeta{Namespace: m.Namespace, Name: m.Name},
		Spec:       v1alpha1.HardwareSpec{BMCRef: &corev1.TypedLocalObjectReference{APIGroup: &group, Kind: machineKind, Name: m.Name}},
	}
	hw := &v1alpha2.Hardware{}
	if err := old.ConvertTo(hw); err != nil {
		return reconcile.TerminalError(fmt.Errorf("converting the Hardware of Machine %s to v1alpha2: %w", key, err))
	}
	hw.Spec.BMC = &v1alpha2.HardwareBMC{Connection: *conn}
	if hw.Annotations == nil {
		hw.Annotations = map[string]string{}
	}
	hw.Annotations[conversion.AnnotationMachine] = key
	if err := r.client.Create(ctx, hw); err != nil {
		// One that exists already is not in the cache yet: it is read on the next attempt.
		return fmt.Errorf("failed to create a Hardware for Machine %s: %w", key, err)
	}
	logger.Info("created a Hardware that holds the BMC connection of a bmc Machine no Hardware referred to", "hardware", key)

	return r.setReason(ctx, m, "")
}

// keep records on m why it was not replaced, and tells with an event when the reason is new.
func (r *MachineMigrationReconciler) keep(ctx context.Context, logger logr.Logger, m *bmcv1.Machine, reason string) error {
	reason = "not moved into a v1alpha2 Hardware: " + reason
	changed, err := setTranslationReason(ctx, r.client, m, reason)
	if err != nil {
		return err
	}
	if changed {
		logger.Info("bmc Machine is kept", "reason", reason)
		r.recorder.Eventf(m, nil, corev1.EventTypeWarning, reasonNotMigrated, "MoveToHardware", "%s", reason)
	}
	return nil
}

// setReason records reason on m, or removes the record when reason is empty.
func (r *MachineMigrationReconciler) setReason(ctx context.Context, m *bmcv1.Machine, reason string) error {
	_, err := setTranslationReason(ctx, r.client, m, reason)
	return err
}

// setTranslationReason records on obj, an object of a kind only v1alpha1 has, why no v1alpha2 object
// replaced it, or removes the record when reason is empty. It reports whether the record changed.
func setTranslationReason(ctx context.Context, c client.Client, obj client.Object, reason string) (bool, error) {
	current, has := obj.GetAnnotations()[conversion.AnnotationTranslation]
	if (reason == "" && !has) || (reason != "" && has && current == reason) {
		return false, nil
	}
	original, ok := obj.DeepCopyObject().(client.Object)
	if !ok {
		return false, fmt.Errorf("copying %T", obj)
	}
	annotations := maps.Clone(obj.GetAnnotations())
	if reason == "" {
		delete(annotations, conversion.AnnotationTranslation)
	} else {
		if annotations == nil {
			annotations = map[string]string{}
		}
		annotations[conversion.AnnotationTranslation] = reason
	}
	obj.SetAnnotations(annotations)
	if err := c.Patch(ctx, obj, client.MergeFrom(original)); err != nil {
		return false, fmt.Errorf("recording why %T %s/%s was not replaced: %w", obj, obj.GetNamespace(), obj.GetName(), err)
	}
	return true, nil
}

// delete deletes the Machine as it was read. One that changed since is not deleted: it is read
// again, and its connection compared again. The deletion does not ask the API server to orphan what
// names the Machine as its owner, which nothing of Tinkerbell does: that leaves the Machine in place,
// marked as being deleted, where no garbage collector runs.
func (r *MachineMigrationReconciler) delete(ctx context.Context, m *bmcv1.Machine) error {
	opts := []client.DeleteOption{
		client.PropagationPolicy(metav1.DeletePropagationBackground),
		client.Preconditions{UID: &m.UID, ResourceVersion: &m.ResourceVersion},
	}
	if err := r.client.Delete(ctx, m, opts...); client.IgnoreNotFound(err) != nil {
		return fmt.Errorf("failed to delete Machine %s/%s, which the BMC connection of its Hardware replaced: %w", m.Namespace, m.Name, err)
	}
	return nil
}

// migratedHardware returns the Hardware that hold a connection translated from the bmc Machine name
// in namespace, ordered by name. They are how a Machine that was deleted is still reached.
func migratedHardware(ctx context.Context, c client.Reader, namespace, name string) ([]v1alpha2.Hardware, error) {
	list := &v1alpha2.HardwareList{}
	if err := c.List(ctx, list, client.InNamespace(namespace), client.MatchingFields{hardwareMachineIndexKey: namespace + "/" + name}); err != nil {
		return nil, fmt.Errorf("failed to list the Hardware that hold the connection of Machine %s/%s: %w", namespace, name, err)
	}
	out := slices.DeleteFunc(list.Items, func(hw v1alpha2.Hardware) bool { return !hasBMCConnection(&hw) })
	slices.SortFunc(out, func(a, b v1alpha2.Hardware) int { return strings.Compare(a.Name, b.Name) })
	return out, nil
}

// SetupWithManager sets up the controller with the Manager. It needs the hardwareBMCRefIndexKey
// index.
//
// A Machine is reconciled when it or its annotations change, and when a Hardware that refers to it
// does: the connection written to the Hardware is what the Machine waits for.
func (r *MachineMigrationReconciler) SetupWithManager(mgr ctrl.Manager, opts ctrlcontroller.Options) error {
	changed := predicate.Or[client.Object](predicate.GenerationChangedPredicate{}, predicate.AnnotationChangedPredicate{})
	return ctrl.NewControllerManagedBy(mgr).
		Named("machinemigration").
		WithOptions(opts).
		For(&bmcv1.Machine{}, builder.WithPredicates(changed)).
		Watches(&v1alpha2.Hardware{}, handler.EnqueueRequestsFromMapFunc(machineOfHardware), builder.WithPredicates(changed)).
		Complete(r)
}

// machineOfHardware maps a Hardware to the bmc Machine its v1alpha1 bmcRef names.
func machineOfHardware(_ context.Context, obj client.Object) []reconcile.Request {
	hw, ok := obj.(*v1alpha2.Hardware)
	if !ok {
		return nil
	}
	ns, name, ok := strings.Cut(bmcRefMachine(hw), "/")
	if !ok {
		return nil
	}
	return []reconcile.Request{{NamespacedName: types.NamespacedName{Namespace: ns, Name: name}}}
}
