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
	DisableConfigMapCache    = disableConfigMapCache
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
