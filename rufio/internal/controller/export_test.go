package controller

import (
	"context"
	"time"

	bmclib "github.com/bmc-toolbox/bmclib/v2"
	"github.com/go-logr/logr"
	"github.com/tinkerbell/tinkerbell/api/v1alpha1/bmc"
)

// Exported for use by tests in the controller_test package. This file is only
// compiled during `go test` and never affects the package's real public API.
var (
	HardwareBMCRefIndexKey   = hardwareBMCRefIndexKey
	HardwareBMCRefIndexFunc  = hardwareBMCRefIndexFunc
	HardwareMachineIndexKey  = hardwareMachineIndexKey
	HardwareMachineIndexFunc = hardwareMachineIndexFunc
	OutOfBandAttributes      = outOfBandAttributes
	HardwareBMCChanged       = hardwareBMCChanged
	ToPowerState             = func(s string) bmc.PowerState { return toPowerState(s).machineStatus() }
	TaskJobIndexKey          = taskJobIndexKey
	TaskJobIndexFunc         = taskJobIndexFunc
	MachineEventFilter       = machineEventFilter
)

// ReconcileInventoryIfDueForTest exposes reconcileInventoryIfDue so tests can
// exercise BMC inventory collection directly, without driving a full
// Reconcile().
func (r *MachineReconciler) ReconcileInventoryIfDueForTest(ctx context.Context, logger logr.Logger, bmcClient *bmclib.Client, bm *bmc.Machine) {
	r.reconcileInventoryIfDue(ctx, logger, bmcClient, bm)
}

// SetNowFunc replaces the clock of the JobReconciler.
func (r *JobReconciler) SetNowFunc(f func() time.Time) { r.nowFunc = f }

// SetTasks says whether the bmc Task kind is installed, as SetupWithManager does.
func (r *JobReconciler) SetTasks(installed bool) { r.tasks = installed }

// SetMachines says whether the bmc Machine kind is installed, as SetupWithManager does.
func (r *HardwareReconciler) SetMachines(installed bool) { r.machines = installed }

// SetNowFunc replaces the clock of the JobMigrationReconciler.
func (r *JobMigrationReconciler) SetNowFunc(f func() time.Time) { r.nowFunc = f }

// SetNowFunc replaces the clock of the MachineMigrationReconciler.
func (r *MachineMigrationReconciler) SetNowFunc(f func() time.Time) { r.nowFunc = f }

// SetNowFunc replaces the clock of the TaskMigrationReconciler.
func (r *TaskMigrationReconciler) SetNowFunc(f func() time.Time) { r.nowFunc = f }

// MachineHardwareGrace is how long a Machine no Hardware refers to is left alone.
const MachineHardwareGrace = machineHardwareGrace

// MachineOfHardware maps a Hardware to the Machine its bmcRef names.
var MachineOfHardware = machineOfHardware

// TaskOperations returns the operations the action of a Task is.
var TaskOperations = taskOperations
