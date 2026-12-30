package controller_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	"github.com/tinkerbell/tinkerbell/api/conversion"
	"github.com/tinkerbell/tinkerbell/api/v1alpha1/bmc"
	tinkerbell "github.com/tinkerbell/tinkerbell/api/v1alpha1/tinkerbell"
	v1alpha2 "github.com/tinkerbell/tinkerbell/api/v1alpha2/tinkerbell"
	bmcv2 "github.com/tinkerbell/tinkerbell/api/v1alpha2/tinkerbell/bmc"
	"github.com/tinkerbell/tinkerbell/rufio/internal/controller"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

// migrationNow is the time of the Machine migration tests.
func migrationNow() time.Time { return time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC) }

// oldMachine is the createMachine Machine, created long before migrationNow.
func oldMachine() *bmc.Machine {
	m := createMachine()
	m.CreationTimestamp = metav1.NewTime(migrationNow().Add(-time.Hour))
	return m
}

func machineRequest(m *bmc.Machine) reconcile.Request {
	return reconcile.Request{NamespacedName: client.ObjectKeyFromObject(m)}
}

func machineExists(t *testing.T, c client.Client, m *bmc.Machine) bool {
	t.Helper()
	err := c.Get(context.Background(), client.ObjectKeyFromObject(m), &bmc.Machine{})
	if err != nil && !apierrors.IsNotFound(err) {
		t.Fatal(err)
	}
	return err == nil
}

func newMachineMigration(c client.Client) (*controller.MachineMigrationReconciler, *events.FakeRecorder) {
	recorder := events.NewFakeRecorder(8)
	r := controller.NewMachineMigrationReconciler(c, recorder)
	r.SetNowFunc(migrationNow)
	return r, recorder
}

// TestMachineMigrationDeletesAMachineItsHardwareReplaced: a Machine is deleted once every Hardware
// whose bmcRef names it holds its connection, and not before.
func TestMachineMigrationDeletesAMachineItsHardwareReplaced(t *testing.T) {
	second := func(hw *v1alpha2.Hardware) *v1alpha2.Hardware {
		hw.Name = "test-hw-2"
		return hw
	}
	own := func() *v1alpha2.Hardware {
		hw := createHardwareForMachine("test-bm")
		hw.Spec.BMC = &v1alpha2.HardwareBMC{Connection: *newConnection("10.0.0.1")}
		return hw
	}
	otherMachine := translatedHardware(t)
	otherMachine.Annotations[conversion.AnnotationMachine] = "test-namespace/another"
	changed := func() *bmc.Machine {
		m := oldMachine()
		m.Spec.Connection.Host = "10.9.9.9"
		return m
	}
	tests := map[string]struct {
		machine  *bmc.Machine
		hardware []*v1alpha2.Hardware
		deleted  bool
	}{
		"its connection is not in the Hardware yet":                   {machine: oldMachine(), hardware: []*v1alpha2.Hardware{createHardwareForMachine("test-bm")}},
		"the Hardware holds its connection":                           {machine: oldMachine(), hardware: []*v1alpha2.Hardware{translatedHardware(t)}, deleted: true},
		"the Hardware holds a connection of its own":                  {machine: oldMachine(), hardware: []*v1alpha2.Hardware{own()}, deleted: true},
		"the Hardware holds the connection it had before":             {machine: changed(), hardware: []*v1alpha2.Hardware{translatedHardware(t)}},
		"the Hardware holds the connection of another Machine":        {machine: oldMachine(), hardware: []*v1alpha2.Hardware{otherMachine}},
		"one of two Hardware does not hold its connection yet":        {machine: oldMachine(), hardware: []*v1alpha2.Hardware{translatedHardware(t), second(createHardwareForMachine("test-bm"))}},
		"both of two Hardware hold its connection":                    {machine: oldMachine(), hardware: []*v1alpha2.Hardware{translatedHardware(t), second(translatedHardware(t))}, deleted: true},
		"a Machine created a moment ago, which its Hardware replaced": {machine: createMachineAt(migrationNow()), hardware: []*v1alpha2.Hardware{translatedHardware(t)}, deleted: true},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			b := newClientBuilder().WithObjects(tt.machine)
			for _, hw := range tt.hardware {
				b = b.WithObjects(hw)
			}
			cl := b.Build()
			r, recorder := newMachineMigration(cl)

			result, err := r.Reconcile(context.Background(), machineRequest(tt.machine))
			if err != nil {
				t.Fatalf("Reconcile() error = %v", err)
			}
			if !result.IsZero() {
				t.Errorf("Reconcile() result = %+v, want none: the Hardware reconciles the Machine when it changes", result)
			}
			if got := !machineExists(t, cl, tt.machine); got != tt.deleted {
				t.Errorf("Machine deleted = %v, want %v", got, tt.deleted)
			}
			if len(recorder.Events) != 0 {
				t.Errorf("event %q, want none", <-recorder.Events)
			}
			// The Hardware are as they were: the connection stays, with the annotation that names the Machine.
			for _, hw := range tt.hardware {
				if diff := cmp.Diff(hw.Spec, getHardware(t, cl, hw).Spec); diff != "" {
					t.Errorf("Hardware %s spec (-before +after):\n%s", hw.Name, diff)
				}
				if diff := cmp.Diff(hw.Annotations, getHardware(t, cl, hw).Annotations); diff != "" {
					t.Errorf("Hardware %s annotations (-before +after):\n%s", hw.Name, diff)
				}
			}
		})
	}
}

func createMachineAt(created time.Time) *bmc.Machine {
	m := createMachine()
	m.CreationTimestamp = metav1.NewTime(created)
	return m
}

// TestMachineMigrationDeletesTheMachineAsItWasRead: a Machine that changed after its connection was
// compared is not deleted, and a Machine of the same name created since is another one.
func TestMachineMigrationDeletesTheMachineAsItWasRead(t *testing.T) {
	machine := oldMachine()
	var got *client.DeleteOptions
	var read *bmc.Machine
	fail := true
	conflict := apierrors.NewConflict(schema.GroupResource{Group: bmc.GroupVersion.Group, Resource: "machines"}, machine.Name, errors.New("the Machine changed"))
	cl := newClientBuilder().WithObjects(machine, translatedHardware(t)).WithInterceptorFuncs(interceptor.Funcs{
		Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
			got = &client.DeleteOptions{}
			got.ApplyOptions(opts)
			read, _ = obj.(*bmc.Machine)
			if fail {
				return conflict
			}
			return c.Delete(ctx, obj, opts...)
		},
	}).Build()
	r, _ := newMachineMigration(cl)

	// The Machine changed in between, if only its status, which the Machine controller writes.
	result, err := r.Reconcile(context.Background(), machineRequest(machine))
	if err != nil {
		t.Fatalf("Reconcile() error = %v, want none: a Machine that changed is read again", err)
	}
	if result.RequeueAfter <= 0 {
		t.Errorf("Reconcile() result = %+v, want another attempt", result)
	}
	if !machineExists(t, cl, machine) {
		t.Fatal("the Machine was deleted")
	}
	if got == nil || read == nil {
		t.Fatal("no delete was attempted")
	}
	// Not Orphan: a Machine deleted that way stays, marked as being deleted, where nothing collects garbage.
	if got.PropagationPolicy == nil || *got.PropagationPolicy != metav1.DeletePropagationBackground {
		t.Errorf("propagation policy = %v, want Background", got.PropagationPolicy)
	}
	p := got.Preconditions
	if p == nil || p.UID == nil || *p.UID != read.UID || p.ResourceVersion == nil || *p.ResourceVersion != read.ResourceVersion || read.ResourceVersion == "" {
		t.Errorf("preconditions = %+v, want the UID and the resourceVersion of the Machine as it was read", p)
	}

	// Any other failure to delete is an error.
	conflict = apierrors.NewForbidden(schema.GroupResource{Group: bmc.GroupVersion.Group, Resource: "machines"}, machine.Name, errors.New("no"))
	if _, err := r.Reconcile(context.Background(), machineRequest(machine)); !apierrors.IsForbidden(err) {
		t.Errorf("Reconcile() error = %v, want the failure to delete", err)
	}

	fail = false
	if _, err := r.Reconcile(context.Background(), machineRequest(machine)); err != nil {
		t.Fatalf("Reconcile() error = %v", err)
	}
	if machineExists(t, cl, machine) {
		t.Error("the Machine was not deleted")
	}
}

// TestMachineMigrationOfAMachineWithoutHardware: a Machine that no Hardware refers to gets a Hardware
// that holds its connection, once it is clear that none is coming, and is then deleted.
func TestMachineMigrationOfAMachineWithoutHardware(t *testing.T) {
	ctx := context.Background()

	t.Run("created a moment ago", func(t *testing.T) {
		machine := createMachineAt(migrationNow().Add(-10 * time.Second))
		cl := newClientBuilder().WithObjects(machine).Build()
		r, _ := newMachineMigration(cl)

		result, err := r.Reconcile(ctx, machineRequest(machine))
		if err != nil {
			t.Fatalf("Reconcile() error = %v", err)
		}
		if want := controller.MachineHardwareGrace - 10*time.Second; result.RequeueAfter != want {
			t.Errorf("Reconcile() requeues after %s, want %s: the rest of the time a Hardware may still come in", result.RequeueAfter, want)
		}
		list := &v1alpha2.HardwareList{}
		if err := cl.List(ctx, list); err != nil {
			t.Fatal(err)
		}
		if len(list.Items) != 0 || !machineExists(t, cl, machine) {
			t.Errorf("%d Hardware, Machine exists = %v; want no Hardware and the Machine", len(list.Items), machineExists(t, cl, machine))
		}
	})

	t.Run("no Hardware came", func(t *testing.T) {
		machine := oldMachine()
		cl := newClientBuilder().WithObjects(machine).Build()
		r, recorder := newMachineMigration(cl)

		if _, err := r.Reconcile(ctx, machineRequest(machine)); err != nil {
			t.Fatalf("Reconcile() error = %v", err)
		}
		hw := &v1alpha2.Hardware{}
		if err := cl.Get(ctx, client.ObjectKeyFromObject(machine), hw); err != nil {
			t.Fatalf("the Hardware of the Machine's name: %v", err)
		}
		if diff := cmp.Diff(machineConnection(t, machine), &hw.Spec.BMC.Connection); diff != "" {
			t.Errorf("connection of the Hardware (-want +got):\n%s", diff)
		}
		if a := hw.Annotations[conversion.AnnotationMachine]; a != "test-namespace/test-bm" {
			t.Errorf("annotation %s = %q, want the Machine", conversion.AnnotationMachine, a)
		}
		// Created as through v1alpha1, with a bmcRef: what names the Machine finds the Hardware by it.
		ref := tinkerbell.HardwareBMCRef(hw)
		if ref == nil || ref.Kind != "Machine" || ref.Name != machine.Name || ref.APIGroup == nil || *ref.APIGroup != bmc.GroupVersion.Group {
			t.Errorf("bmcRef = %+v, want the Machine", ref)
		}
		if got := controller.MachineOfHardware(ctx, hw); len(got) != 1 || got[0].NamespacedName != client.ObjectKeyFromObject(machine) {
			t.Errorf("the Hardware reconciles %v, want the Machine", got)
		}
		if !machineExists(t, cl, machine) {
			t.Fatal("the Machine was deleted in the reconcile that created its Hardware, before the Hardware was read back")
		}

		// The Hardware migration leaves the Hardware as it is: nothing takes the connection away again.
		if _, err := controller.NewHardwareMigrationReconciler(cl).Reconcile(ctx, hardwareRequest(hw)); err != nil {
			t.Fatalf("Hardware migration Reconcile() error = %v", err)
		}
		if diff := cmp.Diff(hw.Spec, getHardware(t, cl, hw).Spec); diff != "" {
			t.Errorf("Hardware spec after its migration (-before +after):\n%s", diff)
		}

		if _, err := r.Reconcile(ctx, machineRequest(machine)); err != nil {
			t.Fatalf("Reconcile() error = %v", err)
		}
		if machineExists(t, cl, machine) {
			t.Error("the Machine was not deleted once its Hardware held its connection")
		}
		if len(recorder.Events) != 0 {
			t.Errorf("event %q, want none", <-recorder.Events)
		}
	})

	t.Run("a Hardware of its name does not refer to it", func(t *testing.T) {
		machine := oldMachine()
		taken := hardwareWithConnection()
		taken.Name = machine.Name
		cl := newClientBuilder().WithObjects(machine, taken).Build()
		r, recorder := newMachineMigration(cl)

		for range 2 {
			if _, err := r.Reconcile(ctx, machineRequest(machine)); err != nil {
				t.Fatalf("Reconcile() error = %v", err)
			}
		}
		got := &bmc.Machine{}
		if err := cl.Get(ctx, client.ObjectKeyFromObject(machine), got); err != nil {
			t.Fatalf("the Machine: %v", err)
		}
		reason := got.Annotations[conversion.AnnotationTranslation]
		if !strings.HasPrefix(reason, "not moved into a v1alpha2 Hardware: ") || !strings.Contains(reason, `Hardware "test-bm"`) {
			t.Errorf("annotation %s = %q, want why the Machine was not moved", conversion.AnnotationTranslation, reason)
		}
		if diff := cmp.Diff(taken.Spec, getHardware(t, cl, taken).Spec); diff != "" {
			t.Errorf("the Hardware of its name (-before +after):\n%s", diff)
		}
		if len(recorder.Events) != 1 || !strings.Contains(<-recorder.Events, "TranslationFailed") {
			t.Errorf("want one Warning event for a reason that did not change, %d left", len(recorder.Events))
		}
	})
}

// TestMachineMigrationKeepsAMachineItCannotMove: a connection with no v1alpha2 form stays where it is.
func TestMachineMigrationKeepsAMachineItCannotMove(t *testing.T) {
	ctx := context.Background()
	machine := oldMachine()
	machine.Spec.Connection.AuthSecretRef.Namespace = "elsewhere"
	hw := createHardwareForMachine("test-bm")
	cl := newClientBuilder().WithObjects(machine, hw).Build()
	r, recorder := newMachineMigration(cl)

	if _, err := r.Reconcile(ctx, machineRequest(machine)); err != nil {
		t.Fatalf("Reconcile() error = %v", err)
	}
	got := &bmc.Machine{}
	if err := cl.Get(ctx, client.ObjectKeyFromObject(machine), got); err != nil {
		t.Fatalf("the Machine: %v", err)
	}
	if reason := got.Annotations[conversion.AnnotationTranslation]; !strings.Contains(reason, "its connection has no v1alpha2 form") {
		t.Errorf("annotation %s = %q, want why", conversion.AnnotationTranslation, reason)
	}
	if len(recorder.Events) != 1 {
		t.Errorf("%d events, want one", len(recorder.Events))
	}
}

// TestJobOfADeletedMachine: a Job created through v1alpha1 names a Machine. Once the Machine is
// deleted, the Job runs against the connection the Machine's Hardware holds.
func TestJobOfADeletedMachine(t *testing.T) {
	second := translatedHardware(t)
	second.Name = "test-hw-2"
	tests := map[string][]client.Object{
		"one Hardware held its connection": {translatedHardware(t)},
		"two Hardware held its connection": {translatedHardware(t), second},
	}
	for name, hardware := range tests {
		t.Run(name, func(t *testing.T) {
			job := newJob(powerOp(bmcv2.PowerOperationOn))
			job.Annotations = map[string]string{conversion.AnnotationMachine: "test-namespace/test-bm"}
			var hosts []string
			provider := &testProvider{Powerstate: "on", PowerSetOK: true}
			cl := newClientBuilder().WithObjects(job, createSecret()).WithObjects(hardware...).Build()
			r := controller.NewJobReconciler(cl, cl, recordHosts(newTestClient(provider), &hosts))

			if _, err := r.Reconcile(context.Background(), jobRequest(job)); err != nil {
				t.Fatalf("Reconcile() error = %v", err)
			}
			if got := getJob(t, cl, job); !bmcv2.HasConditionStatus(got.Status.Conditions, bmcv2.ConditionTypeCompleted, bmcv2.ConditionStatusTrue) {
				t.Errorf("status = %+v, want Completed", got.Status)
			}
			if len(hosts) != 1 || hosts[0] != createMachine().Spec.Connection.Host {
				t.Errorf("connected to %v, want the host of the Machine", hosts)
			}
		})
	}

	t.Run("nothing held its connection", func(t *testing.T) {
		job := newJob(powerOp(bmcv2.PowerOperationOn))
		job.Annotations = map[string]string{conversion.AnnotationMachine: "test-namespace/test-bm"}
		cl := newClientBuilder().WithObjects(job, createSecret()).Build()
		r := controller.NewJobReconciler(cl, cl, newTestClient(&testProvider{}))
		if _, err := r.Reconcile(context.Background(), jobRequest(job)); !apierrors.IsNotFound(err) {
			t.Errorf("Reconcile() error = %v, want the Machine not found, to try again", err)
		}
	})
}

func TestMachineOfHardware(t *testing.T) {
	ctx := context.Background()
	want := []reconcile.Request{{NamespacedName: types.NamespacedName{Namespace: "test-namespace", Name: "test-bm"}}}
	if diff := cmp.Diff(want, controller.MachineOfHardware(ctx, createHardwareForMachine("test-bm"))); diff != "" {
		t.Errorf("a Hardware whose bmcRef names a Machine (-want +got):\n%s", diff)
	}
	if got := controller.MachineOfHardware(ctx, hardwareWithConnection()); got != nil {
		t.Errorf("a Hardware without a bmcRef reconciles %v, want nothing", got)
	}
	if got := controller.MachineOfHardware(ctx, createMachine()); got != nil {
		t.Errorf("another kind reconciles %v, want nothing", got)
	}
}
