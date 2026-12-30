package controller_test

import (
	"context"
	"errors"
	"testing"
	"time"

	common "github.com/bmc-toolbox/common"
	"github.com/go-logr/logr"
	"github.com/google/go-cmp/cmp"
	"github.com/tinkerbell/tinkerbell/api/conversion"
	"github.com/tinkerbell/tinkerbell/api/v1alpha1/bmc"
	v1alpha2 "github.com/tinkerbell/tinkerbell/api/v1alpha2/tinkerbell"
	"github.com/tinkerbell/tinkerbell/rufio/internal/controller"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/events"
	"sigs.k8s.io/controller-runtime/pkg/event"
)

// hardwareWithConnection is a v1alpha2 Hardware with a BMC connection of its own.
func hardwareWithConnection() *v1alpha2.Hardware {
	return &v1alpha2.Hardware{
		TypeMeta:   metav1.TypeMeta{APIVersion: v1alpha2.GroupVersion.String(), Kind: "Hardware"},
		ObjectMeta: metav1.ObjectMeta{Name: "test-hw", Namespace: "test-namespace"},
		Spec:       v1alpha2.HardwareSpec{BMC: &v1alpha2.HardwareBMC{Connection: *newConnection("10.0.0.1")}},
	}
}

// translatedHardware is a Hardware whose connection was translated from the createMachine Machine.
func translatedHardware(t *testing.T) *v1alpha2.Hardware {
	t.Helper()
	hw := createHardwareForMachine("test-bm")
	hw.Spec.BMC = &v1alpha2.HardwareBMC{Connection: *machineConnection(t, createMachine())}
	hw.Annotations[conversion.AnnotationMachine] = "test-namespace/test-bm"
	return hw
}

func conditionsWithoutTimes(conds []metav1.Condition) []metav1.Condition {
	out := make([]metav1.Condition, 0, len(conds))
	for _, c := range conds {
		c.LastTransitionTime = metav1.Time{}
		c.ObservedGeneration = 0
		out = append(out, c)
	}
	return out
}

func TestHardwarePollsItsOwnConnection(t *testing.T) {
	ctx := context.Background()
	hw := hardwareWithConnection()
	cl := newInventoryTestClient(hw, createSecret())
	provider := &testProvider{
		Powerstate:      "on",
		InventoryDevice: &common.Device{BIOS: &common.BIOS{Common: common.Common{Vendor: "Dell Inc."}}},
	}
	r := controller.NewHardwareReconciler(cl, events.NewFakeRecorder(4), newTestClient(provider), time.Minute, 0, true)

	result, err := r.Reconcile(ctx, hardwareRequest(hw))
	if err != nil {
		t.Fatalf("Reconcile() error = %v", err)
	}
	if result.RequeueAfter != time.Minute {
		t.Errorf("Reconcile() result = %+v, want a requeue after the power check interval", result)
	}
	got := getHardware(t, cl, hw)
	want := []metav1.Condition{
		{Type: v1alpha2.HardwareConditionContactable, Status: metav1.ConditionTrue, Reason: v1alpha2.HardwareReasonReachable},
		{Type: v1alpha2.HardwareConditionPoweredOn, Status: metav1.ConditionTrue, Reason: v1alpha2.HardwareReasonOn},
	}
	if diff := cmp.Diff(want, conditionsWithoutTimes(got.Status.Conditions)); diff != "" {
		t.Errorf("conditions (-want +got):\n%s", diff)
	}
	if inv := controller.OutOfBandAttributes(got); inv == nil || inv.BIOS == nil || inv.BIOS.Vendor != "Dell Inc." {
		t.Errorf("status.attributes.outOfBand = %+v, want the collected inventory", inv)
	}

	// Polling again: same state, so the conditions keep their times, and the
	// inventory is not due.
	if _, err := r.Reconcile(ctx, hardwareRequest(hw)); err != nil {
		t.Fatalf("Reconcile() error = %v", err)
	}
	again := getHardware(t, cl, hw)
	if diff := cmp.Diff(got.Status.Conditions, again.Status.Conditions); diff != "" {
		t.Errorf("conditions changed while the BMC state did not (-before +after):\n%s", diff)
	}
	calls, opens := provider.recorded()
	if diff := cmp.Diff([]string{"PowerStateGet", "Inventory", "PowerStateGet"}, calls); diff != "" {
		t.Errorf("BMC calls (-want +got):\n%s", diff)
	}
	if opens != 2 {
		t.Errorf("opened %d BMC sessions, want one per poll", opens)
	}

	// Powered off.
	provider.setPowerState("off")
	if _, err := r.Reconcile(ctx, hardwareRequest(hw)); err != nil {
		t.Fatalf("Reconcile() error = %v", err)
	}
	got = getHardware(t, cl, hw)
	if !meta.IsStatusConditionFalse(got.Status.Conditions, v1alpha2.HardwareConditionPoweredOn) {
		t.Errorf("conditions = %v, want PoweredOn False (off)", conditionTriples(got.Status.Conditions))
	}
}

func TestHardwareUnreachableBMC(t *testing.T) {
	hw := hardwareWithConnection()
	cl := newInventoryTestClient(hw, createSecret())
	provider := &testProvider{ErrOpen: errors.New("unreachable")}
	r := controller.NewHardwareReconciler(cl, events.NewFakeRecorder(4), newTestClient(provider), time.Minute, 0, true)

	result, err := r.Reconcile(context.Background(), hardwareRequest(hw))
	if err != nil {
		t.Fatalf("Reconcile() error = %v", err)
	}
	if result.RequeueAfter != time.Minute {
		t.Errorf("Reconcile() result = %+v, want a requeue after the power check interval", result)
	}
	got := getHardware(t, cl, hw)
	contactable := meta.FindStatusCondition(got.Status.Conditions, v1alpha2.HardwareConditionContactable)
	if contactable == nil || contactable.Status != metav1.ConditionFalse || contactable.Message == "" {
		t.Errorf("Contactable = %+v, want False with the error", contactable)
	}
	if !meta.IsStatusConditionPresentAndEqual(got.Status.Conditions, v1alpha2.HardwareConditionPoweredOn, metav1.ConditionUnknown) {
		t.Errorf("conditions = %v, want PoweredOn Unknown", conditionTriples(got.Status.Conditions))
	}
}

// TestHardwareTranslatedFromMachine checks that the BMC of a Hardware whose
// connection was translated from a Machine is not polled a second time: the
// Machine controller polls the Machine, and the Hardware shows its state. Once
// the Machine is gone, deleted because the connection replaced it, the Hardware
// is polled itself.
func TestHardwareTranslatedFromMachine(t *testing.T) {
	ctx := context.Background()
	machine := createMachine()
	changed := metav1.NewTime(time.Now().Add(-time.Hour).Truncate(time.Second))
	machine.Status = bmc.MachineStatus{
		Power:      bmc.Off,
		Conditions: []bmc.MachineCondition{{Type: bmc.Contactable, Status: bmc.ConditionTrue, LastUpdateTime: changed, Message: "ok"}},
	}
	hw := translatedHardware(t)
	cl := newInventoryTestClient(hw, machine, createSecret())
	provider := &testProvider{Powerstate: "on"}
	r := controller.NewHardwareReconciler(cl, events.NewFakeRecorder(4), newTestClient(provider), time.Minute, 0, true)

	result, err := r.Reconcile(ctx, hardwareRequest(hw))
	if err != nil {
		t.Fatalf("Reconcile() error = %v", err)
	}
	if !result.IsZero() {
		t.Errorf("Reconcile() result = %+v, want no requeue: Machine changes trigger it", result)
	}
	if calls, opens := provider.recorded(); len(calls) != 0 || opens != 0 {
		t.Errorf("BMC calls = %v in %d sessions, want none", calls, opens)
	}
	got := getHardware(t, cl, hw)
	contactable := meta.FindStatusCondition(got.Status.Conditions, v1alpha2.HardwareConditionContactable)
	if contactable == nil || contactable.Status != metav1.ConditionTrue || contactable.Message != "ok" || !contactable.LastTransitionTime.Equal(&changed) {
		t.Errorf("Contactable = %+v, want the Machine's", contactable)
	}
	if !meta.IsStatusConditionFalse(got.Status.Conditions, v1alpha2.HardwareConditionPoweredOn) {
		t.Errorf("conditions = %v, want PoweredOn False (off), as the Machine", conditionTriples(got.Status.Conditions))
	}

	// The Machine is gone: nothing polls it, and the connection is the Hardware's own.
	if err := cl.Delete(ctx, machine); err != nil {
		t.Fatal(err)
	}
	result, err = r.Reconcile(ctx, hardwareRequest(hw))
	if err != nil {
		t.Fatalf("Reconcile() error = %v", err)
	}
	if result.RequeueAfter != time.Minute {
		t.Errorf("Reconcile() result = %+v, want a requeue after the power check interval: nothing else polls the BMC", result)
	}
	if calls, opens := provider.recorded(); opens != 1 || len(calls) == 0 {
		t.Errorf("BMC calls = %v in %d sessions, want the Hardware polled once", calls, opens)
	}
	got = getHardware(t, cl, hw)
	contactable = meta.FindStatusCondition(got.Status.Conditions, v1alpha2.HardwareConditionContactable)
	if contactable == nil || contactable.Status != metav1.ConditionTrue || contactable.Message == "ok" {
		t.Errorf("Contactable = %+v, want True from the poll of the Hardware", contactable)
	}
	if !meta.IsStatusConditionTrue(got.Status.Conditions, v1alpha2.HardwareConditionPoweredOn) {
		t.Errorf("conditions = %v, want PoweredOn True (on), as the BMC says", conditionTriples(got.Status.Conditions))
	}
	if got.Annotations[conversion.AnnotationMachine] == "" || !cmp.Equal(hw.Spec, got.Spec) {
		t.Errorf("the Hardware changed: annotations %v, spec %+v", got.Annotations, got.Spec)
	}
}

func TestHardwareWithoutBMCDropsConditions(t *testing.T) {
	hw := hardwareWithConnection()
	hw.Spec.BMC = nil
	hw.Status.Conditions = []metav1.Condition{
		{Type: v1alpha2.HardwareConditionContactable, Status: metav1.ConditionTrue, Reason: v1alpha2.HardwareReasonReachable},
		{Type: v1alpha2.HardwareConditionPoweredOn, Status: metav1.ConditionTrue, Reason: v1alpha2.HardwareReasonOn},
	}
	cl := newInventoryTestClient(hw)
	provider := &testProvider{}
	r := controller.NewHardwareReconciler(cl, events.NewFakeRecorder(4), newTestClient(provider), time.Minute, 0, true)

	if _, err := r.Reconcile(context.Background(), hardwareRequest(hw)); err != nil {
		t.Fatalf("Reconcile() error = %v", err)
	}
	if got := getHardware(t, cl, hw); len(got.Status.Conditions) != 0 {
		t.Errorf("conditions = %v, want none", conditionTriples(got.Status.Conditions))
	}
	if _, opens := provider.recorded(); opens != 0 {
		t.Errorf("opened %d BMC sessions, want none", opens)
	}
}

func TestHardwareRefreshInventoryAnnotation(t *testing.T) {
	ctx := context.Background()
	hw := hardwareWithConnection()
	fresh := metav1.Now()
	hw.Annotations = map[string]string{"tinkerbell.org/refresh-inventory": trueString}
	hw.Status.Attributes = &v1alpha2.HardwareAttributes{OutOfBand: &v1alpha2.Attributes{LastUpdated: &fresh}}
	cl := newInventoryTestClient(hw, createSecret())
	provider := &testProvider{Powerstate: "on", InventoryDevice: &common.Device{BIOS: &common.BIOS{Common: common.Common{Vendor: "Dell Inc."}}}}
	r := controller.NewHardwareReconciler(cl, events.NewFakeRecorder(4), newTestClient(provider), time.Minute, 0, true)

	if _, err := r.Reconcile(ctx, hardwareRequest(hw)); err != nil {
		t.Fatalf("Reconcile() error = %v", err)
	}
	if provider.InventoryCalls != 1 {
		t.Errorf("Inventory() called %d times, want 1: the annotation forces a refresh", provider.InventoryCalls)
	}
	got := getHardware(t, cl, hw)
	if _, ok := got.Annotations["tinkerbell.org/refresh-inventory"]; ok {
		t.Error("refresh-inventory annotation still present after a successful collection")
	}
	if meta.FindStatusCondition(got.Status.Conditions, v1alpha2.HardwareConditionContactable) == nil || meta.FindStatusCondition(got.Status.Conditions, v1alpha2.HardwareConditionPoweredOn) == nil {
		t.Errorf("conditions = %v, want Contactable and PoweredOn", conditionTriples(got.Status.Conditions))
	}
}

// TestMachineSkipsHardwareWithOwnConnection checks that the Machine controller
// does not collect inventory for a Hardware that refers to it but has a BMC
// connection of its own: the Hardware controller collects it from that BMC.
func TestMachineSkipsHardwareWithOwnConnection(t *testing.T) {
	bm := createMachine()
	hw := createHardwareForMachine(bm.Name)
	hw.Spec.BMC = &v1alpha2.HardwareBMC{Connection: *newConnection("10.0.0.1")}
	provider := &testProvider{InventoryDevice: &common.Device{BIOS: &common.BIOS{Common: common.Common{Vendor: "Dell Inc."}}}}
	cl := newInventoryTestClient(hw)
	r := controller.NewMachineReconciler(cl, events.NewFakeRecorder(2), newTestClient(provider), 0, 0, true)

	r.ReconcileInventoryIfDueForTest(context.Background(), logr.Discard(), newOpenTestBMCClient(t, provider), bm)

	if provider.InventoryCalls != 0 {
		t.Errorf("Inventory() called %d times, want 0", provider.InventoryCalls)
	}
}

func TestHardwareBMCChangedPredicate(t *testing.T) {
	base := hardwareWithConnection()
	tests := map[string]struct {
		change func(*v1alpha2.Hardware)
		want   bool
	}{
		"status only": {
			change: func(h *v1alpha2.Hardware) {
				h.Status.Conditions = []metav1.Condition{{Type: v1alpha2.HardwareConditionPoweredOn, Status: metav1.ConditionTrue, Reason: v1alpha2.HardwareReasonOn}}
			},
		},
		"another part of the spec": {
			change: func(h *v1alpha2.Hardware) { h.Spec.Agent = &v1alpha2.Agent{ID: "52:54:00:00:00:01"} },
		},
		"another annotation": {
			change: func(h *v1alpha2.Hardware) { h.Annotations = map[string]string{"example.com/x": "y"} },
		},
		"the BMC connection": {
			change: func(h *v1alpha2.Hardware) { h.Spec.BMC.Host = "10.0.0.2" },
			want:   true,
		},
		"the translated Machine": {
			change: func(h *v1alpha2.Hardware) {
				h.Annotations = map[string]string{conversion.AnnotationMachine: "test-namespace/test-bm"}
			},
			want: true,
		},
		"a requested inventory refresh": {
			change: func(h *v1alpha2.Hardware) {
				h.Annotations = map[string]string{"tinkerbell.org/refresh-inventory": trueString}
			},
			want: true,
		},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			newer := base.DeepCopy()
			tt.change(newer)
			if got := controller.HardwareBMCChanged.Update(event.UpdateEvent{ObjectOld: base, ObjectNew: newer}); got != tt.want {
				t.Errorf("Update() = %v, want %v", got, tt.want)
			}
		})
	}
	if !controller.HardwareBMCChanged.Create(event.CreateEvent{Object: base}) {
		t.Error("Create() = false, want true")
	}
}

// conditionTriples lists the conditions of a Hardware as "Type=Status/Reason", in order.
func conditionTriples(conds []metav1.Condition) []string {
	var out []string
	for _, c := range conds {
		out = append(out, c.Type+"="+string(c.Status)+"/"+c.Reason)
	}

	return out
}

// TestHardwareWithoutTheMachineKind: where the bmc Machine CRD is not installed, no Machine is polled
// for a connection that was migrated from one, so the Hardware is polled as any other.
func TestHardwareWithoutTheMachineKind(t *testing.T) {
	hw := translatedHardware(t)
	cl := newInventoryTestClient(hw, createSecret())
	provider := &testProvider{Powerstate: "on"}
	r := controller.NewHardwareReconciler(cl, events.NewFakeRecorder(4), newTestClient(provider), time.Minute, 0, false)
	r.SetMachines(false)

	result, err := r.Reconcile(context.Background(), hardwareRequest(hw))
	if err != nil {
		t.Fatalf("Reconcile() error = %v", err)
	}
	if result.RequeueAfter != time.Minute {
		t.Errorf("Reconcile() result = %+v, want the Hardware polled again after the power check interval", result)
	}
	if diff := cmp.Diff([]string{"PowerStateGet"}, mustCalls(provider)); diff != "" {
		t.Errorf("BMC calls (-want +got):\n%s", diff)
	}
	got := getHardware(t, cl, hw)
	if !meta.IsStatusConditionTrue(got.Status.Conditions, v1alpha2.HardwareConditionContactable) || !meta.IsStatusConditionTrue(got.Status.Conditions, v1alpha2.HardwareConditionPoweredOn) {
		t.Errorf("conditions = %v, want Contactable and PoweredOn, as the BMC said", conditionTriples(got.Status.Conditions))
	}
}
