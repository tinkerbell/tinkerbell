package controller_test

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/google/go-cmp/cmp"
	"github.com/tinkerbell/tinkerbell/api/conversion"
	"github.com/tinkerbell/tinkerbell/api/v1alpha1/bmc"
	v1alpha2 "github.com/tinkerbell/tinkerbell/api/v1alpha2/tinkerbell"
	bmcv2 "github.com/tinkerbell/tinkerbell/api/v1alpha2/tinkerbell/bmc"
	"github.com/tinkerbell/tinkerbell/crd"
	"github.com/tinkerbell/tinkerbell/rufio/internal/controller"
	corev1 "k8s.io/api/core/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/wait"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	ctrlcontroller "sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
	"sigs.k8s.io/yaml"
)

// decodeCRDs returns the CRDs named names of the given API version of Tinkerbell.
func decodeCRDs(t *testing.T, version map[string][]byte, names ...string) []*apiextensionsv1.CustomResourceDefinition {
	t.Helper()
	var out []*apiextensionsv1.CustomResourceDefinition
	for _, name := range names {
		c := &apiextensionsv1.CustomResourceDefinition{}
		if err := yaml.UnmarshalStrict(version[name], c); err != nil {
			t.Fatalf("failed to decode CRD %s: %v", name, err)
		}
		out = append(out, c)
	}
	return out
}

// runRufio starts a real API server with crds and, once before has created what is there when Rufio
// starts, the Rufio controllers, as Reconciler.SetupWithManager registers them. It returns a client
// of the API server. The test fails if the manager does: a controller that watches a kind the API
// server does not serve keeps it from starting.
func runRufio(t *testing.T, crds []*apiextensionsv1.CustomResourceDefinition, provider *testProvider, before func(ctx context.Context, c client.Client)) (context.Context, client.Client) {
	t.Helper()
	env := &envtest.Environment{CRDInstallOptions: envtest.CRDInstallOptions{CRDs: crds}}
	cfg, err := env.Start()
	if err != nil {
		t.Fatalf("failed to start the API server: %v", err)
	}
	t.Cleanup(func() {
		if err := env.Stop(); err != nil {
			t.Errorf("failed to stop the API server: %v", err)
		}
	})
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)

	c, err := client.New(cfg, client.Options{Scheme: newScheme()})
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "test-namespace"}}); err != nil {
		t.Fatal(err)
	}
	before(ctx, c)

	opts := ctrl.Options{
		Scheme:                 controller.DefaultScheme(),
		Logger:                 logr.Discard(),
		Metrics:                metricsserver.Options{BindAddress: "0"},
		HealthProbeBindAddress: "0",
	}
	controller.DisableConfigMapCache(&opts)
	mgr, err := ctrl.NewManager(cfg, opts)
	if err != nil {
		t.Fatal(err)
	}
	// The names of the controllers are taken when a second manager is set up in one process.
	skipNameValidation := true
	controllers := ctrlcontroller.Options{SkipNameValidation: &skipNameValidation, CacheSyncTimeout: 20 * time.Second}
	if err := controller.NewReconciler(mgr.GetClient()).SetupWithManager(ctx, mgr, newTestClient(provider), time.Minute, 0, false, controllers); err != nil {
		t.Fatal(err)
	}
	stopped := make(chan error, 1)
	go func() { stopped <- mgr.Start(ctx) }()
	t.Cleanup(func() {
		cancel()
		if err := <-stopped; err != nil {
			t.Errorf("the manager failed: %v", err)
		}
	})

	return ctx, c
}

// eventually waits until done says so.
func eventually(ctx context.Context, t *testing.T, what string, done func() bool) {
	t.Helper()
	if err := wait.PollUntilContextTimeout(ctx, 100*time.Millisecond, 45*time.Second, true, func(context.Context) (bool, error) {
		return done(), nil
	}); err != nil {
		t.Fatalf("%s: %v", what, err)
	}
}

// TestRufioAgainstAnAPIServer runs the Rufio controllers together, in a manager, against a real API
// server: what the tests of one reconciler with a fake client cannot show is that the controllers
// are told of what they wait for, and that the API server accepts what they write. Set
// KUBEBUILDER_ASSETS to the directory with the etcd and kube-apiserver binaries; without it the test
// is skipped.
func TestRufioAgainstAnAPIServer(t *testing.T) {
	if os.Getenv("KUBEBUILDER_ASSETS") == "" {
		t.Skip("KUBEBUILDER_ASSETS is not set")
	}

	// An upgrade in the middle of a Job: the v1alpha1 Job controller powered the machine on, then off,
	// and was waiting for it to be off before setting the boot device.
	t.Run("a Job that a v1alpha1 controller left in the middle", func(t *testing.T) {
		crds := append(
			decodeCRDs(t, crd.TinkerbellV1Alpha2, "hardware.tinkerbell.org", "jobs.bmc.tinkerbell.org"),
			decodeCRDs(t, crd.TinkerbellDefaults, "machines.bmc.tinkerbell.org", "tasks.bmc.tinkerbell.org")...,
		)
		provider := &testProvider{Powerstate: "off", PowerSetOK: true, BootdeviceOK: true}
		actions := []bmc.Action{powerAction(bmc.PowerOn), powerAction(bmc.PowerHardOff), pxeAction()}
		job := legacyJob(t, actions...)
		// A Task of its own, which is not the Job's to delete and which the Task controller runs. Once
		// it ended, a Job of its name replaces it.
		alone := &bmc.Task{
			ObjectMeta: metav1.ObjectMeta{Namespace: job.Namespace, Name: "alone"},
			Spec:       bmc.TaskSpec{Task: pxeAction(), Connection: createMachine().Spec.Connection},
		}

		ctx, c := runRufio(t, crds, provider, func(ctx context.Context, c client.Client) {
			for _, obj := range []client.Object{createMachine(), createSecret(), alone} {
				if err := c.Create(ctx, obj); err != nil {
					t.Fatal(err)
				}
			}
			status := job.Status
			job.UID, job.ResourceVersion = "", ""
			if err := c.Create(ctx, job); err != nil {
				t.Fatal(err)
			}
			job.Status = status
			if err := c.Status().Update(ctx, job); err != nil {
				t.Fatal(err)
			}
			for i, state := range []string{taskCompleted, taskStarted} {
				task := taskOf(job, i, state)
				task.Spec = bmc.TaskSpec{Task: actions[i], Connection: createMachine().Spec.Connection}
				status := task.Status
				// Now: an operation that was performed long ago has timed out.
				status.StartTime = &metav1.Time{Time: time.Now()}
				if err := c.Create(ctx, task); err != nil {
					t.Fatal(err)
				}
				task.Status = status
				if err := c.Status().Update(ctx, task); err != nil {
					t.Fatal(err)
				}
			}
		})

		got := &bmcv2.Job{}
		eventually(ctx, t, "the Job did not complete", func() bool {
			if err := c.Get(ctx, client.ObjectKeyFromObject(job), got); err != nil {
				return false
			}
			return bmcv2.HasConditionStatus(got.Status.Conditions, bmcv2.ConditionTypeCompleted, bmcv2.ConditionStatusTrue)
		})
		if got.Status.CompletedOperations != 3 {
			t.Errorf("completedOperations = %d, want 3", got.Status.CompletedOperations)
		}
		record := &bmcv2.Job{}
		eventually(ctx, t, "the Task of its own was not replaced by a Job that says it completed", func() bool {
			return c.Get(ctx, client.ObjectKeyFromObject(alone), record) == nil &&
				bmcv2.HasConditionStatus(record.Status.Conditions, bmcv2.ConditionTypeCompleted, bmcv2.ConditionStatusTrue)
		})
		if record.Annotations[controller.AnnotationTask] == "" || record.Spec.Connection == nil || len(record.Spec.Operations) != 1 || record.Status.CompletedOperations != 1 {
			t.Errorf("the Job of the Task of its own: annotations %v, spec %+v, status %+v", record.Annotations, record.Spec, record.Status)
		}
		// No Task is left: those of the Job are in its status, and the one of its own is a Job.
		eventually(ctx, t, "Tasks are left", func() bool {
			tasks := &bmc.TaskList{}
			return c.List(ctx, tasks) == nil && len(tasks.Items) == 0
		})
		// What the Tasks performed is not performed again: neither power action, and the boot device is
		// set once for the Job and once by the Task of its own, whose Job does not set it again.
		var power, boot int
		for _, call := range mustCalls(provider) {
			switch {
			case strings.HasPrefix(call, "PowerSet("):
				power++
			case strings.HasPrefix(call, "BootDeviceSet("):
				boot++
			}
		}
		if power != 0 || boot != 2 {
			t.Errorf("BMC calls %v: %d power actions and %d boot devices set, want 0 and 2", mustCalls(provider), power, boot)
		}
	})

	// A bmc Machine and the Hardware that names it, as v1alpha1 had them: the connection moves into the
	// Hardware, the Machine is deleted, and the Hardware is polled from then on.
	t.Run("a Machine and the Hardware that names it", func(t *testing.T) {
		crds := append(
			decodeCRDs(t, crd.TinkerbellV1Alpha2, "hardware.tinkerbell.org", "jobs.bmc.tinkerbell.org"),
			decodeCRDs(t, crd.TinkerbellDefaults, "machines.bmc.tinkerbell.org", "tasks.bmc.tinkerbell.org")...,
		)
		provider := &testProvider{Powerstate: "on", PowerSetOK: true}
		machine, hw := createMachine(), createHardwareForMachine("test-bm")
		// A Job created through v1alpha1 after the Machine is gone still names it.
		late := toV1Alpha2(t, v1alpha1Job(powerAction(bmc.PowerOn)))
		late.Name, late.UID, late.ResourceVersion = "late", "", ""

		ctx, c := runRufio(t, crds, provider, func(ctx context.Context, c client.Client) {
			for _, obj := range []client.Object{createSecret(), machine, hw} {
				if err := c.Create(ctx, obj); err != nil {
					t.Fatal(err)
				}
			}
		})

		eventually(ctx, t, "the Machine was not deleted", func() bool {
			return apierrors.IsNotFound(c.Get(ctx, client.ObjectKeyFromObject(machine), &bmc.Machine{}))
		})
		got := &v1alpha2.Hardware{}
		eventually(ctx, t, "the Hardware was not polled through the connection it got from the Machine", func() bool {
			if err := c.Get(ctx, client.ObjectKeyFromObject(hw), got); err != nil {
				return false
			}
			c := meta.FindStatusCondition(got.Status.Conditions, v1alpha2.HardwareConditionContactable)
			return c != nil && c.Status == metav1.ConditionTrue && c.Reason == v1alpha2.HardwareReasonReachable
		})
		if diff := cmp.Diff(machineConnection(t, machine), &got.Spec.BMC.Connection); diff != "" {
			t.Errorf("connection of the Hardware (-want +got):\n%s", diff)
		}
		if got.Annotations[conversion.AnnotationMachine] != "test-namespace/test-bm" {
			t.Errorf("annotations = %v, want the one that names the Machine", got.Annotations)
		}

		if err := c.Create(ctx, late); err != nil {
			t.Fatal(err)
		}
		eventually(ctx, t, "a Job that names the Machine did not complete", func() bool {
			job := &bmcv2.Job{}
			return c.Get(ctx, client.ObjectKeyFromObject(late), job) == nil &&
				bmcv2.HasConditionStatus(job.Status.Conditions, bmcv2.ConditionTypeCompleted, bmcv2.ConditionStatusTrue)
		})
	})

	// The end of the move to v1alpha2: the CRDs of the kinds only v1alpha1 has are removed.
	t.Run("without the bmc Machine and Task CRDs", func(t *testing.T) {
		crds := decodeCRDs(t, crd.TinkerbellV1Alpha2, "hardware.tinkerbell.org", "jobs.bmc.tinkerbell.org")
		provider := &testProvider{Powerstate: "on", PowerSetOK: true}
		hw := hardwareWithConnection()
		job := newJob(powerOp(bmcv2.PowerOperationOn))
		job.Spec.HardwareRef = &bmcv2.SimpleReference{Name: hw.Name}

		ctx, c := runRufio(t, crds, provider, func(ctx context.Context, c client.Client) {
			for _, obj := range []client.Object{createSecret(), hw, job} {
				if err := c.Create(ctx, obj); err != nil {
					t.Fatal(err)
				}
			}
		})

		eventually(ctx, t, "the Job did not complete", func() bool {
			got := &bmcv2.Job{}
			return c.Get(ctx, client.ObjectKeyFromObject(job), got) == nil &&
				bmcv2.HasConditionStatus(got.Status.Conditions, bmcv2.ConditionTypeCompleted, bmcv2.ConditionStatusTrue)
		})
		eventually(ctx, t, "the Hardware was not polled", func() bool {
			got := &v1alpha2.Hardware{}
			return c.Get(ctx, client.ObjectKeyFromObject(hw), got) == nil && meta.IsStatusConditionTrue(got.Status.Conditions, v1alpha2.HardwareConditionContactable)
		})
	})
}
