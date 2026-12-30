package controller

import (
	"context"
	"time"

	"github.com/avast/retry-go/v4"
	bmclib "github.com/bmc-toolbox/bmclib/v2"
	"github.com/go-logr/logr"
	v1alpha2 "github.com/tinkerbell/tinkerbell/api/v1alpha2/tinkerbell"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/client-go/tools/events"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// bmcPoller is what the Machine and Hardware reconcilers share in polling a BMC: the
// clients, the intervals, reading the power state and collecting the inventory over a
// connection already open. Each reconciler keeps only what it reports in its own status.
type bmcPoller struct {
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

// newBMCPoller returns a bmcPoller. A zero interval is the default one.
func newBMCPoller(c client.Client, recorder events.EventRecorder, bmcClient ClientFunc, powerCheckInterval, inventoryRefreshInterval time.Duration, inventoryCollectionEnabled bool) bmcPoller {
	return bmcPoller{
		client:                     c,
		recorder:                   recorder,
		bmcClient:                  bmcClient,
		powerCheckInterval:         ternary(powerCheckInterval > 0, powerCheckInterval, machineRequeueInterval),
		inventoryRefreshInterval:   ternary(inventoryRefreshInterval > 0, inventoryRefreshInterval, defaultInventoryRefreshInterval),
		inventoryCollectionEnabled: inventoryCollectionEnabled,
	}
}

// power reads the power state of the BMC. A failure is evented on obj, the object whose BMC it is.
func (p *bmcPoller) power(ctx context.Context, bmcClient *bmclib.Client, obj client.Object) (powerState, error) {
	state, _, err := readPowerState(ctx, bmcClient)
	if err != nil {
		p.recorder.Eventf(obj, nil, corev1.EventTypeWarning, "GetPowerStateFailed", "GetPowerState", "%v", err)
		return powerUnknown, err
	}

	return state, nil
}

// inventoryDue reports whether the inventory of the BMC polled for source is to be collected
// into hw now: collection is on, hw has not opted out and the inventory is due.
func (p *bmcPoller) inventoryDue(hw *v1alpha2.Hardware, source client.Object) bool {
	return p.inventoryCollectionEnabled &&
		hw.Annotations[disableOutOfBandInventoryAnnotation] != trueString &&
		dueForInventoryRefresh(hw, source, p.inventoryRefreshInterval)
}

// collectInventory collects the inventory over the open connection into the status of hw. source
// is the object whose BMC is polled: the Machine, or hw itself. Failures are logged and evented on
// source, never returned: they must not affect what the caller reports.
func (p *bmcPoller) collectInventory(ctx context.Context, logger logr.Logger, bmcClient *bmclib.Client, hw *v1alpha2.Hardware, source client.Object) {
	if err := reconcileInventory(ctx, p.client, logger, bmcClient, hw); err != nil {
		logger.Error(err, "BMC inventory collection failed")
		p.recorder.Eventf(source, nil, corev1.EventTypeWarning, "InventoryUnreachable", "GetInventory", "get BMC inventory: %v", err)
		return
	}
	clearRefreshInventoryAnnotation(ctx, p.client, p.recorder, logger, source, p.retryTimer)
}
