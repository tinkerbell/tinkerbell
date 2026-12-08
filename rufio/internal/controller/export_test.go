package controller

import (
	"context"

	bmclib "github.com/bmc-toolbox/bmclib/v2"
	"github.com/go-logr/logr"
	"github.com/tinkerbell/tinkerbell/api/v1alpha1/bmc"
	ctrlcontroller "sigs.k8s.io/controller-runtime/pkg/controller"
)

// Exported for use by tests in the controller_test package. This file is only
// compiled during `go test` and never affects the package's real public API.
var (
	HardwareBMCRefIndexKey  = hardwareBMCRefIndexKey
	HardwareBMCRefIndexFunc = hardwareBMCRefIndexFunc
	OutOfBandAttributes     = outOfBandAttributes
	ToPowerState            = toPowerState
	DisableConfigMapCache   = disableConfigMapCache
	MachineRequeueInterval  = machineRequeueInterval
	MachineRetryBaseDelay   = machineRetryBaseDelay
	NewMachineRateLimiter   = newMachineRateLimiter
	MachineEventFilter      = machineEventFilter
)

// ReconcileInventoryIfDueForTest exposes reconcileInventoryIfDue so tests can
// exercise BMC inventory collection directly, without driving a full
// Reconcile().
func (r *MachineReconciler) ReconcileInventoryIfDueForTest(ctx context.Context, logger logr.Logger, bmcClient *bmclib.Client, bm *bmc.Machine) {
	r.reconcileInventoryIfDue(ctx, logger, bmcClient, bm)
}

// ControllerOptionsForTest exposes controllerOptions so tests can check the
// Machine controller's rate limiter without starting a manager.
func (r *MachineReconciler) ControllerOptionsForTest(opts ctrlcontroller.Options) ctrlcontroller.Options {
	return r.controllerOptions(opts)
}
