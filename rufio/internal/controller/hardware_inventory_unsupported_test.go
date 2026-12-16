package controller_test

import (
	"context"
	"testing"
	"time"

	bmclib "github.com/bmc-toolbox/bmclib/v2"
	"github.com/bmc-toolbox/bmclib/v2/providers"
	"github.com/go-logr/logr"
	"github.com/jacobweinstock/registrar"
	bmcv2 "github.com/tinkerbell/tinkerbell/api/v1alpha2/tinkerbell/bmc"
	"github.com/tinkerbell/tinkerbell/rufio/internal/controller"
	"k8s.io/client-go/tools/events"
)

// TestHardwareWithoutInventoryProvider checks that a BMC no provider of which collects inventory (such
// as IPMI-only) is not a failure for the Hardware controller either: no event, and the attempt is
// recorded, so the next one waits a refresh interval instead of warning on every poll.
func TestHardwareWithoutInventoryProvider(t *testing.T) {
	hw := hardwareWithConnection()
	cl := newInventoryTestClient(hw, createSecret())
	recorder := events.NewFakeRecorder(10)
	provider := &noInventoryProvider{p: &testProvider{Powerstate: "on"}}
	clientFunc := func(ctx context.Context, _ logr.Logger, conn *bmcv2.Connection, creds controller.Credentials) (*bmclib.Client, error) {
		reg := registrar.NewRegistry()
		reg.Register("noinventory", "ipmi", registrar.Features{providers.FeaturePowerState}, nil, provider)
		cl := bmclib.NewClient(conn.Host, creds.Username, creds.Password, bmclib.WithRegistry(reg))
		return cl, cl.Open(ctx)
	}
	r := controller.NewHardwareReconciler(cl, recorder, clientFunc, time.Minute, 0, true)

	if _, err := r.Reconcile(context.Background(), hardwareRequest(hw)); err != nil {
		t.Fatalf("Reconcile() error = %v", err)
	}
	if len(recorder.Events) != 0 {
		t.Errorf("got event %q, want none for a BMC that does not support inventory", <-recorder.Events)
	}
	got := getHardware(t, cl, hw)
	if oob := controller.OutOfBandAttributes(got); oob == nil || oob.LastUpdated == nil {
		t.Errorf("Status.Attributes.OutOfBand = %+v, want LastUpdated set so the next attempt waits a refresh interval", oob)
	}
}
