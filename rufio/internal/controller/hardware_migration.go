package controller

import (
	"context"
	"fmt"
	"strings"

	v1alpha1 "github.com/tinkerbell/tinkerbell/api/v1alpha1/tinkerbell"

	"github.com/go-logr/logr"
	"github.com/tinkerbell/tinkerbell/api/conversion"
	bmcv1 "github.com/tinkerbell/tinkerbell/api/v1alpha1/bmc"
	v1alpha2 "github.com/tinkerbell/tinkerbell/api/v1alpha2/tinkerbell"
	"github.com/tinkerbell/tinkerbell/api/v1alpha2/tinkerbell/bmc"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	ctrlcontroller "sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

// hardwareMachineIndexKey indexes v1alpha2 Hardware by the bmc Machine, as
// "namespace/name", their BMC connection was translated from: the value of the
// conversion.AnnotationMachine annotation.
const hardwareMachineIndexKey = ".metadata.annotations.machine"

// hardwareMachineIndexFunc is the IndexerFunc for hardwareMachineIndexKey.
func hardwareMachineIndexFunc(obj client.Object) []string {
	if m := obj.GetAnnotations()[conversion.AnnotationMachine]; m != "" {
		return []string{m}
	}
	return nil
}

// bmcRefMachine returns the bmc Machine the v1alpha1 bmcRef of hw names, as
// "namespace/name", or "" if it names none. A bmcRef is a local reference: the
// Machine is in the namespace of the Hardware.
func bmcRefMachine(hw *v1alpha2.Hardware) string {
	ref := v1alpha1.HardwareBMCRef(hw)
	if ref == nil || ref.Kind != machineKind || ref.Name == "" {
		return ""
	}
	if ref.APIGroup != nil && *ref.APIGroup != "" && *ref.APIGroup != bmcv1.GroupVersion.Group {
		return ""
	}
	return hw.Namespace + "/" + ref.Name
}

// HardwareMigrationReconciler moves the bmc Machine of a Hardware into the Hardware.
//
// A v1alpha1 Hardware named, in its bmcRef, the bmc Machine that held the connection to its BMC. A
// v1alpha2 Hardware holds the connection in spec.bmc, and its conversion keeps the bmcRef. For a
// Hardware whose bmcRef names a Machine this controller:
//
//   - finds the Machine;
//   - maps it: its connection in v1alpha2 form
//     (bmcv1.Convert_v1alpha1_Machine_To_v1alpha2_HardwareBMC);
//   - writes that to spec.bmc of the Hardware, with the annotation conversion.AnnotationMachine
//     naming the Machine, unless the Hardware changed since it was read.
//
// It does not delete the Machine: the MachineMigrationReconciler does, once every Hardware that names
// the Machine holds its connection. The annotation stays. It marks the connection as the Machine's:
// a Job created through v1alpha1 that names the Machine runs against it, and a Machine that is created
// again replaces it. While the annotation is there the connection also follows the bmcRef: a bmcRef
// naming another Machine moves that one, a removed bmcRef removes the connection. A connection without
// the annotation was set by a user and is never changed; to take over a migrated connection, remove
// the annotation.
type HardwareMigrationReconciler struct {
	client client.Client
}

// NewHardwareMigrationReconciler returns a new HardwareMigrationReconciler.
func NewHardwareMigrationReconciler(c client.Client) *HardwareMigrationReconciler {
	return &HardwareMigrationReconciler{client: c}
}

//+kubebuilder:rbac:groups=tinkerbell.org,resources=hardware,verbs=get;list;watch;update;patch
//+kubebuilder:rbac:groups=bmc.tinkerbell.org,resources=machines,verbs=get;list;watch

// Reconcile moves the bmc Machine of a Hardware into its spec.bmc.
func (r *HardwareMigrationReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	logger := ctrl.LoggerFrom(ctx).WithName("controllers/HardwareMigration").WithValues("hardware", req.NamespacedName)

	hw := &v1alpha2.Hardware{}
	if err := r.client.Get(ctx, req.NamespacedName, hw); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if !hw.DeletionTimestamp.IsZero() {
		return ctrl.Result{}, nil
	}

	if err := r.translateBootMode(ctx, logger, hw); err != nil {
		return ctrl.Result{}, err
	}

	machine := bmcRefMachine(hw)
	translated := hw.Annotations[conversion.AnnotationMachine]
	var current *bmc.Connection
	if hasBMCConnection(hw) {
		current = &hw.Spec.BMC.Connection
	}

	switch {
	case translated == "" && current != nil:
		// Set by a user.
		return ctrl.Result{}, nil
	case machine == "" && translated == "":
		return ctrl.Result{}, nil
	case machine == "":
		// The bmcRef was removed, so is the connection translated from it.
		logger.Info("removing the BMC connection translated from a Machine the Hardware no longer refers to", "machine", translated)
		return ctrl.Result{}, r.patch(ctx, hw, nil, "")
	}

	ns, name, _ := strings.Cut(machine, "/")
	m := &bmcv1.Machine{}
	if err := r.client.Get(ctx, types.NamespacedName{Namespace: ns, Name: name}, m); err != nil {
		if apierrors.IsNotFound(err) {
			// Translated when it is created. A connection translated before stays: it replaced the
			// Machine, which was deleted for it.
			logger.V(1).Info("bmc Machine not found", "machine", machine)
			return ctrl.Result{}, nil
		}
		return ctrl.Result{}, fmt.Errorf("failed to get Machine %s: %w", machine, err)
	}
	// The Machine moves into the Hardware through its custom conversion to a spec.bmc.
	conn, err := connectionOf(m)
	if err != nil {
		return ctrl.Result{}, reconcile.TerminalError(fmt.Errorf("translating Machine %s: %w", machine, err))
	}
	if translated == machine && current != nil && equality.Semantic.DeepEqual(current, conn) {
		return ctrl.Result{}, nil
	}

	logger.Info("translating the BMC connection of a bmc Machine into the Hardware", "machine", machine)
	return ctrl.Result{}, r.patch(ctx, hw, conn, machine)
}

// patch sets the BMC connection of hw and the annotation naming the Machine it
// was translated from, or removes both when machine is "". The patch fails if hw
// changed since it was read, so a connection a user sets at the same time is not
// overwritten. spec.bmc is the connection, and a connection needs a host, so
// removing it removes spec.bmc with its other fields.
func (r *HardwareMigrationReconciler) patch(ctx context.Context, hw *v1alpha2.Hardware, conn *bmc.Connection, machine string) error {
	patch := client.MergeFromWithOptions(hw.DeepCopy(), client.MergeFromWithOptimisticLock{})
	if conn == nil {
		hw.Spec.BMC = nil
	} else {
		if hw.Spec.BMC == nil {
			hw.Spec.BMC = &v1alpha2.HardwareBMC{}
			// The firmware the Hardware's v1alpha1 interfaces say with dhcp.uefi, rather than
			// the default, UEFI: v1alpha1 booted them that way. Not when someone chose one.
			if mode, ok := v1alpha1.V1Alpha1FirmwareMode(hw); ok && !v1alpha1.BootModeChosen(hw) && (hw.Spec.Platform == nil || hw.Spec.Platform.Firmware == "") {
				if hw.Spec.Platform == nil {
					hw.Spec.Platform = &v1alpha2.Platform{}
				}
				hw.Spec.Platform.Firmware = mode
			}
		}
		hw.Spec.BMC.Connection = *conn
	}
	annotations := hw.GetAnnotations()
	if machine == "" {
		delete(annotations, conversion.AnnotationMachine)
	} else {
		if annotations == nil {
			annotations = map[string]string{}
		}
		annotations[conversion.AnnotationMachine] = machine
	}
	hw.SetAnnotations(annotations)
	if err := r.client.Patch(ctx, hw, patch); err != nil {
		return fmt.Errorf("failed to patch Hardware %s/%s BMC connection: %w", hw.Namespace, hw.Name, err)
	}
	return nil
}

// translateBootMode sets the firmware of a Hardware whose BMC connection was
// translated from a Machine to the one its v1alpha1 interfaces say with
// dhcp.uefi, unless someone chose it. Before the firmware was translated with
// the connection, the translation gave such Hardware the default, UEFI;
// v1alpha1 booted it with EFI only when an interface set dhcp.uefi.
func (r *HardwareMigrationReconciler) translateBootMode(ctx context.Context, logger logr.Logger, hw *v1alpha2.Hardware) error {
	want, pending := v1alpha1.TranslatedBootModePending(hw)
	if !pending {
		return nil
	}

	logger.Info("setting the firmware of a Hardware whose BMC connection was translated from a Machine to the one its v1alpha1 interfaces say", "firmware", want)
	patch := client.MergeFromWithOptions(hw.DeepCopy(), client.MergeFromWithOptimisticLock{})
	if hw.Spec.Platform == nil {
		hw.Spec.Platform = &v1alpha2.Platform{}
	}
	hw.Spec.Platform.Firmware = want
	if err := r.client.Patch(ctx, hw, patch); err != nil {
		return fmt.Errorf("failed to patch Hardware %s/%s firmware: %w", hw.Namespace, hw.Name, err)
	}
	return nil
}

// SetupWithManager sets up the controller with the Manager. It needs the
// hardwareBMCRefIndexKey and hardwareMachineIndexKey indexes.
func (r *HardwareMigrationReconciler) SetupWithManager(mgr ctrl.Manager, opts ctrlcontroller.Options) error {
	return ctrl.NewControllerManagedBy(mgr).
		Named("hardwaremigration").
		WithOptions(opts).
		For(&v1alpha2.Hardware{}, builder.WithPredicates(predicate.Or[client.Object](predicate.GenerationChangedPredicate{}, predicate.AnnotationChangedPredicate{}))).
		Watches(&bmcv1.Machine{},
			handler.EnqueueRequestsFromMapFunc(r.machineHardware),
			builder.WithPredicates(predicate.GenerationChangedPredicate{}),
		).
		Complete(r)
}

// machineHardware maps a Machine to the Hardware whose bmcRef names it or whose
// connection was translated from it.
func (r *HardwareMigrationReconciler) machineHardware(ctx context.Context, m client.Object) []reconcile.Request {
	return hardwareOfMachine(ctx, r.client, m, true)
}

// hardwareOfMachine returns requests for the Hardware whose connection was
// translated from the Machine m and, with byBMCRef, the Hardware whose bmcRef
// names it.
func hardwareOfMachine(ctx context.Context, c client.Client, m client.Object, byBMCRef bool) []reconcile.Request {
	seen := map[types.NamespacedName]bool{}
	var reqs []reconcile.Request
	add := func(list *v1alpha2.HardwareList) {
		for _, hw := range list.Items {
			key := types.NamespacedName{Namespace: hw.Namespace, Name: hw.Name}
			if !seen[key] {
				seen[key] = true
				reqs = append(reqs, reconcile.Request{NamespacedName: key})
			}
		}
	}
	logger := ctrl.LoggerFrom(ctx)
	list := &v1alpha2.HardwareList{}
	if err := c.List(ctx, list, client.InNamespace(m.GetNamespace()), client.MatchingFields{hardwareMachineIndexKey: m.GetNamespace() + "/" + m.GetName()}); err != nil {
		logger.Error(err, "listing the Hardware translated from a Machine", "machine", client.ObjectKeyFromObject(m))
	}
	add(list)
	if byBMCRef {
		list = &v1alpha2.HardwareList{}
		if err := c.List(ctx, list, client.InNamespace(m.GetNamespace()), client.MatchingFields{hardwareBMCRefIndexKey: m.GetName()}); err != nil {
			logger.Error(err, "listing the Hardware that refer to a Machine", "machine", client.ObjectKeyFromObject(m))
		}
		add(list)
	}
	return reqs
}
