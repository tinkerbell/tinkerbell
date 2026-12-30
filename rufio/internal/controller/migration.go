package controller

import (
	"fmt"

	bmcv1 "github.com/tinkerbell/tinkerbell/api/v1alpha1/bmc"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/runtime/schema"
	ctrl "sigs.k8s.io/controller-runtime"
	ctrlcontroller "sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
)

// Two v1alpha1 kinds kept a part of themselves in objects of another kind, one that v1alpha2 does not
// have:
//
//   - a Job ran its actions through bmc Tasks, which held how far the Job got. A v1alpha2 Job holds that
//     in its status.
//   - a Hardware named the bmc Machine that held the connection to its BMC. A v1alpha2 Hardware holds
//     it in spec.bmc.
//
// The API server converts one object at a time, between the versions of its own kind, so a conversion
// cannot move a Task into a Job or a Machine into a Hardware. A migration controller does: it finds the
// objects of the old kind that belong to an object, maps them into it, writes the object unless it
// changed in the meantime, and deletes them. No object of a kind that only v1alpha1 has is left:
//
//   - JobMigrationReconciler moves the Tasks of a Job into its status and deletes them.
//   - HardwareMigrationReconciler moves the Machine of a Hardware into its spec.bmc.
//   - MachineMigrationReconciler deletes a Machine once the Hardware that name it hold its connection,
//     and gives a Machine that no Hardware names a Hardware of its own.
//   - TaskMigrationReconciler replaces a Task that no Job controls, once it ended, with a Job that
//     says how it ended, and deletes it.
//
// The controllers that act on the object wait for its migration: a Job is not run while it has Tasks,
// and the Tasks of a Job are not run at all (JobReconciler, TaskReconciler); a Hardware whose
// connection follows a Machine is polled once the Machine is gone (HardwareReconciler); a Job that
// replaced a Task is never run.

const (
	// jobKind is the kind of a Job.
	jobKind = "Job"
	// taskKind is the kind of a bmc Task.
	taskKind = "Task"
)

// legacyKinds says which of the bmc kinds that only v1alpha1 has are installed in the cluster.
type legacyKinds struct {
	machines bool
	tasks    bool
}

// installedLegacyKinds asks the API server, through mapper, which of the legacy kinds it serves. A
// kind whose CRD was removed has no objects to migrate and cannot be watched: a controller that
// watches it would keep the manager from starting.
//
// The answer is the one at startup. A CRD that is installed later is seen when Rufio starts again.
func installedLegacyKinds(mapper meta.RESTMapper) (legacyKinds, error) {
	machines, err := kindInstalled(mapper, bmcv1.GroupVersion.WithKind(machineKind))
	if err != nil {
		return legacyKinds{}, err
	}
	tasks, err := kindInstalled(mapper, bmcv1.GroupVersion.WithKind(taskKind))
	if err != nil {
		return legacyKinds{}, err
	}
	return legacyKinds{machines: machines, tasks: tasks}, nil
}

// kindInstalled reports whether the API server serves gvk. Only its answer that it does not counts as
// no: any other failure to find out is an error.
func kindInstalled(mapper meta.RESTMapper, gvk schema.GroupVersionKind) (bool, error) {
	if _, err := mapper.RESTMapping(gvk.GroupKind(), gvk.Version); err != nil {
		if meta.IsNoMatchError(err) {
			return false, nil
		}
		return false, fmt.Errorf("finding out whether the kind %s is installed: %w", gvk, err)
	}
	return true, nil
}

// setupMigrations registers the migration controllers with mgr, each only when the kind it migrates
// is installed. The controllers that wait for a migration are registered with it (see
// Reconciler.SetupWithManager), so nothing waits for a migration that does not run.
func setupMigrations(mgr ctrl.Manager, legacy legacyKinds, opts ctrlcontroller.Options) error {
	if legacy.machines {
		if err := NewHardwareMigrationReconciler(mgr.GetClient()).SetupWithManager(mgr, opts); err != nil {
			return fmt.Errorf("unable to create Hardware migration controller: %w", err)
		}
		if err := NewMachineMigrationReconciler(mgr.GetClient(), mgr.GetEventRecorder("machine-migration-controller")).SetupWithManager(mgr, opts); err != nil {
			return fmt.Errorf("unable to create Machine migration controller: %w", err)
		}
	}
	if legacy.tasks {
		if err := NewJobMigrationReconciler(mgr.GetClient(), mgr.GetAPIReader()).SetupWithManager(mgr, opts); err != nil {
			return fmt.Errorf("unable to create Job migration controller: %w", err)
		}
		if err := NewTaskMigrationReconciler(mgr.GetClient(), mgr.GetAPIReader(), mgr.GetEventRecorder("task-migration-controller")).SetupWithManager(mgr, opts); err != nil {
			return fmt.Errorf("unable to create Task migration controller: %w", err)
		}
	}

	return nil
}

// onlyDeletions lets through the deletion of an object and nothing else.
func onlyDeletions() predicate.Predicate {
	return predicate.Funcs{
		CreateFunc:  func(event.CreateEvent) bool { return false },
		UpdateFunc:  func(event.UpdateEvent) bool { return false },
		GenericFunc: func(event.GenericEvent) bool { return false },
	}
}
