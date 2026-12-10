package controller_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	common "github.com/bmc-toolbox/common"
	"github.com/tinkerbell/tinkerbell/api/v1alpha1/bmc"
	tinkerbell "github.com/tinkerbell/tinkerbell/api/v1alpha1/tinkerbell"
	"github.com/tinkerbell/tinkerbell/rufio/internal/controller"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	"k8s.io/client-go/util/workqueue"
	ctrlclient "sigs.k8s.io/controller-runtime/pkg/client"
	ctrlcontroller "sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

func TestMachineReconcile(t *testing.T) {
	tests := map[string]struct {
		provider  *testProvider
		shouldErr bool
		secret    *corev1.Secret
		machine   *bmc.Machine
	}{
		"success power on": {
			provider: &testProvider{Powerstate: "on"},
			secret:   createSecret(),
		},
		"success power off": {
			provider: &testProvider{Powerstate: "off"},
			secret:   createSecret(),
		},
		"success power on with RPC provider": {
			provider: &testProvider{Powerstate: "on", Proto: "rpc"},
			secret:   createHMACSecret(),
			machine:  createMachineWithRPC(createHMACSecret()),
		},
		"success power on with RPC provider w/o secrets": {
			provider: &testProvider{Powerstate: "on", Proto: "rpc"},
			secret:   createSecret(),
			machine:  createMachineWithRPC(nil),
		},
		"fail to find secret with RPC provider": {
			provider:  &testProvider{Powerstate: "on", Proto: "rpc"},
			secret:    createHMACSecret(),
			shouldErr: true,
			machine: createMachineWithRPC(&corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: "test-namespace",
					Name:      "test-bm-auths",
				},
				Data: map[string][]byte{
					"secret": []byte("test"),
				},
			}),
		},
		"success power on with a secret reference without a namespace": {
			provider: &testProvider{Powerstate: "on"},
			secret:   createSecret(),
			machine:  withoutSecretNamespaces(createMachine()),
		},
		"success power on with RPC provider and a secret reference without a namespace": {
			provider: &testProvider{Powerstate: "on", Proto: "rpc"},
			secret:   createHMACSecret(),
			machine:  withoutSecretNamespaces(createMachineWithRPC(createHMACSecret())),
		},
		"fail on open": {
			shouldErr: true,
			provider:  &testProvider{ErrOpen: errors.New("failed to open connection")},
			secret:    createSecret(),
		},
		"fail on power get": {
			shouldErr: true,
			provider:  &testProvider{ErrPowerStateGet: errors.New("failed to set power state")},
			secret:    createSecret(),
		},
		"fail bad power state": {
			provider: &testProvider{Powerstate: "bad"},
			secret:   createSecret(),
		},
		"fail on close": {
			provider: &testProvider{ErrClose: errors.New("failed to close connection")},
			secret:   createSecret(),
		},
		"fail secret not found": {
			provider:  &testProvider{Powerstate: "on"},
			shouldErr: true,
			secret:    &corev1.Secret{},
		},
		"fail secret username not found": {
			provider:  &testProvider{Powerstate: "on"},
			shouldErr: true,
			secret: &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: "test-namespace",
					Name:      "test-bm-auth",
				},
				Data: map[string][]byte{
					"password": []byte("test"),
				},
			},
		},
		"fail secret password not found": {
			provider:  &testProvider{Powerstate: "on"},
			shouldErr: true,
			secret: &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: "test-namespace",
					Name:      "test-bm-auth",
				},
				Data: map[string][]byte{
					"username": []byte("test"),
				},
			},
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			var bm *bmc.Machine
			if tt.machine != nil {
				bm = tt.machine
			} else {
				bm = createMachine()
			}

			client := newClientBuilder().
				WithObjects(bm, tt.secret).
				Build()

			fakeRecorder := events.NewFakeRecorder(2)

			reconciler := controller.NewMachineReconciler(
				client,
				fakeRecorder,
				newTestClient(tt.provider),
				0,
				0,
				true,
			)

			req := reconcile.Request{
				NamespacedName: types.NamespacedName{
					Namespace: "test-namespace",
					Name:      "test-bm",
				},
			}

			result, err := reconciler.Reconcile(context.Background(), req)
			if !tt.shouldErr && err != nil {
				t.Fatalf("expected no error, got %v", err)
			}
			if tt.shouldErr && err == nil {
				t.Fatal("expected error, got nil")
			}

			// A failed reconcile must leave the retry to the rate limiter, which only backs off
			// when the result is empty. A successful one checks the BMC again after the interval.
			if tt.shouldErr && !result.IsZero() {
				t.Fatalf("expected an empty result on error, got %+v", result)
			}
			if !tt.shouldErr && result.RequeueAfter != controller.MachineRequeueInterval {
				t.Fatalf("expected RequeueAfter %v, got %+v", controller.MachineRequeueInterval, result)
			}
		})
	}
}

// TestMachineReconcileFailedContactSetsStatus checks that a failed BMC contact still records
// the Machine as not Contactable before the reconcile returns its error.
func TestMachineReconcileFailedContactSetsStatus(t *testing.T) {
	tests := map[string]struct {
		provider    *testProvider
		wantMessage string
	}{
		"fail on open": {
			provider:    &testProvider{ErrOpen: errors.New("failed to open connection")},
			wantMessage: "failed to open connection",
		},
		"fail on power get": {
			provider:    &testProvider{ErrPowerStateGet: errors.New("failed to get power state")},
			wantMessage: "failed to get power state",
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			bm := createMachine()
			bm.Status.Power = bmc.On
			bm.SetCondition(bmc.Contactable, bmc.ConditionTrue)
			client := newClientBuilder().WithObjects(bm, createSecret()).Build()
			reconciler := controller.NewMachineReconciler(client, events.NewFakeRecorder(2), newTestClient(tt.provider), 0, 0, false)

			key := types.NamespacedName{Namespace: bm.Namespace, Name: bm.Name}
			if _, err := reconciler.Reconcile(context.Background(), reconcile.Request{NamespacedName: key}); err == nil {
				t.Fatal("expected error, got nil")
			}

			got := &bmc.Machine{}
			if err := client.Get(context.Background(), key, got); err != nil {
				t.Fatalf("getting Machine: %v", err)
			}
			if got.Status.Power != bmc.Unknown {
				t.Errorf("expected power %q, got %q", bmc.Unknown, got.Status.Power)
			}
			var contactable *bmc.MachineCondition
			for i := range got.Status.Conditions {
				if got.Status.Conditions[i].Type == bmc.Contactable {
					contactable = &got.Status.Conditions[i]
				}
			}
			if contactable == nil {
				t.Fatal("expected a Contactable condition, got none")
			}
			if contactable.Status != bmc.ConditionFalse {
				t.Errorf("expected Contactable %q, got %q", bmc.ConditionFalse, contactable.Status)
			}
			if !strings.Contains(contactable.Message, tt.wantMessage) {
				t.Errorf("expected Contactable message to contain %q, got %q", tt.wantMessage, contactable.Message)
			}
		})
	}
}

// TestMachineReconcileRecoversAfterFailedContact reconciles a Machine whose BMC fails, then
// recovers. The failed reconcile returns an error and an empty result, so the rate limiter
// schedules the retry. Once the BMC answers, the Machine is Contactable again and is next
// checked after the power check interval.
func TestMachineReconcileRecoversAfterFailedContact(t *testing.T) {
	tests := map[string]struct {
		fail    func(*testProvider)
		recover func(*testProvider)
	}{
		"open fails, then succeeds": {
			fail:    func(p *testProvider) { p.ErrOpen = errors.New("failed to open connection") },
			recover: func(p *testProvider) { p.ErrOpen = nil },
		},
		"power read fails, then succeeds": {
			fail:    func(p *testProvider) { p.ErrPowerStateGet = errors.New("failed to get power state") },
			recover: func(p *testProvider) { p.ErrPowerStateGet = nil },
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			bm := createMachine()
			provider := &testProvider{Powerstate: "on"}
			tt.fail(provider)
			client := newClientBuilder().WithObjects(bm, createSecret()).Build()
			reconciler := controller.NewMachineReconciler(client, events.NewFakeRecorder(4), newTestClient(provider), 0, 0, false)
			key := types.NamespacedName{Namespace: bm.Namespace, Name: bm.Name}
			req := reconcile.Request{NamespacedName: key}

			result, err := reconciler.Reconcile(context.Background(), req)
			if err == nil {
				t.Fatal("failed contact: expected error, got nil")
			}
			if !result.IsZero() {
				t.Fatalf("failed contact: expected an empty result, got %+v", result)
			}
			if got := contactableStatus(t, client, key); got != bmc.ConditionFalse {
				t.Fatalf("failed contact: expected Contactable %q, got %q", bmc.ConditionFalse, got)
			}

			tt.recover(provider)
			result, err = reconciler.Reconcile(context.Background(), req)
			if err != nil {
				t.Fatalf("recovered contact: expected no error, got %v", err)
			}
			if result.RequeueAfter != controller.MachineRequeueInterval {
				t.Fatalf("recovered contact: expected RequeueAfter %v, got %+v", controller.MachineRequeueInterval, result)
			}
			if got := contactableStatus(t, client, key); got != bmc.ConditionTrue {
				t.Fatalf("recovered contact: expected Contactable %q, got %q", bmc.ConditionTrue, got)
			}
		})
	}
}

// contactableStatus returns the status of the Machine's Contactable condition, or an empty
// status if it has none.
func contactableStatus(t *testing.T, c ctrlclient.Client, key types.NamespacedName) bmc.ConditionStatus {
	t.Helper()
	got := &bmc.Machine{}
	if err := c.Get(context.Background(), key, got); err != nil {
		t.Fatalf("getting Machine: %v", err)
	}
	for _, cond := range got.Status.Conditions {
		if cond.Type == bmc.Contactable {
			return cond.Status
		}
	}
	return ""
}

// TestMachineReconcileSkipsInventoryWhenPowerReadFails checks that a Machine whose power
// state read fails doesn't also collect inventory: the Machine is retried with backoff, and
// each retry would query a failing BMC again.
func TestMachineReconcileSkipsInventoryWhenPowerReadFails(t *testing.T) {
	tests := map[string]struct {
		errPowerStateGet   error
		wantInventoryCalls int
	}{
		"power read succeeds": {
			wantInventoryCalls: 1,
		},
		"power read fails": {
			errPowerStateGet:   errors.New("failed to get power state"),
			wantInventoryCalls: 0,
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			bm := createMachine()
			provider := &testProvider{
				Powerstate:       "on",
				ErrPowerStateGet: tt.errPowerStateGet,
				InventoryDevice:  &common.Device{},
			}
			client := newClientBuilder().
				WithStatusSubresource(&tinkerbell.Hardware{}).
				WithObjects(bm, createSecret(), createHardwareForMachine(bm.Name)).
				Build()
			reconciler := controller.NewMachineReconciler(client, events.NewFakeRecorder(4), newTestClient(provider), 0, 0, true)

			key := types.NamespacedName{Namespace: bm.Namespace, Name: bm.Name}
			_, _ = reconciler.Reconcile(context.Background(), reconcile.Request{NamespacedName: key})

			if provider.InventoryCalls != tt.wantInventoryCalls {
				t.Fatalf("expected %d Inventory() calls, got %d", tt.wantInventoryCalls, provider.InventoryCalls)
			}
		})
	}
}

func TestMachineRateLimiter(t *testing.T) {
	base := controller.MachineRetryBaseDelay
	machineA := reconcile.Request{NamespacedName: types.NamespacedName{Namespace: "ns", Name: "a"}}
	machineB := reconcile.Request{NamespacedName: types.NamespacedName{Namespace: "ns", Name: "b"}}

	t.Run("doubles from the base delay up to the cap", func(t *testing.T) {
		limiter := controller.NewMachineRateLimiter(8 * base)
		want := []time.Duration{base, 2 * base, 4 * base, 8 * base, 8 * base}
		for i, w := range want {
			if got := limiter.When(machineA); got != w {
				t.Fatalf("retry %d: expected %v, got %v", i+1, w, got)
			}
		}
	})

	t.Run("counts failures per Machine", func(t *testing.T) {
		limiter := controller.NewMachineRateLimiter(time.Hour)
		limiter.When(machineA)
		limiter.When(machineA)
		if got := limiter.When(machineB); got != base {
			t.Fatalf("expected %v for another Machine, got %v", base, got)
		}
	})

	t.Run("a success resets the backoff", func(t *testing.T) {
		limiter := controller.NewMachineRateLimiter(time.Hour)
		limiter.When(machineA)
		limiter.When(machineA)
		limiter.Forget(machineA)
		if got := limiter.When(machineA); got != base {
			t.Fatalf("expected %v after Forget, got %v", base, got)
		}
	})

	t.Run("an interval below the base delay caps every retry", func(t *testing.T) {
		limiter := controller.NewMachineRateLimiter(time.Second)
		for i := range 3 {
			if got := limiter.When(machineA); got != time.Second {
				t.Fatalf("retry %d: expected %v, got %v", i+1, time.Second, got)
			}
		}
	})
}

func TestMachineControllerOptions(t *testing.T) {
	// An interval above the base delay, so the test can tell the cap from the base.
	base := controller.MachineRetryBaseDelay
	reconciler := controller.NewMachineReconciler(newClientBuilder().Build(), events.NewFakeRecorder(1), nil, 4*base, 0, false)

	t.Run("sets the Machine rate limiter", func(t *testing.T) {
		opts := reconciler.ControllerOptionsForTest(ctrlcontroller.Options{MaxConcurrentReconciles: 3})
		if opts.RateLimiter == nil {
			t.Fatal("expected a rate limiter, got nil")
		}
		if opts.MaxConcurrentReconciles != 3 {
			t.Fatalf("expected MaxConcurrentReconciles 3, got %d", opts.MaxConcurrentReconciles)
		}
		// The delays start at the base delay and cap at the power check interval.
		req := reconcile.Request{NamespacedName: types.NamespacedName{Namespace: "ns", Name: "a"}}
		want := []time.Duration{base, 2 * base, 4 * base, 4 * base}
		for i, w := range want {
			if got := opts.RateLimiter.When(req); got != w {
				t.Fatalf("retry %d: expected %v, got %v", i+1, w, got)
			}
		}
	})

	t.Run("replaces a rate limiter in the shared options", func(t *testing.T) {
		shared := workqueue.NewTypedItemExponentialFailureRateLimiter[reconcile.Request](time.Millisecond, time.Second)
		opts := reconciler.ControllerOptionsForTest(ctrlcontroller.Options{RateLimiter: shared})
		req := reconcile.Request{NamespacedName: types.NamespacedName{Namespace: "ns", Name: "a"}}
		if got := opts.RateLimiter.When(req); got != base {
			t.Fatalf("expected the Machine limiter's first delay %v, got %v", base, got)
		}
	})
}

func TestMachineEventFilter(t *testing.T) {
	filter := controller.MachineEventFilter()

	old := createMachine()
	old.Generation = 1

	statusOnly := old.DeepCopy()
	statusOnly.SetCondition(bmc.Contactable, bmc.ConditionFalse, bmc.WithMachineConditionMessage("provider: ipmitool: timeout"))
	statusOnly.Status.Power = bmc.Unknown

	specChange := old.DeepCopy()
	specChange.Generation = 2
	specChange.Spec.Connection.Host = "10.0.0.2"

	annotationChange := old.DeepCopy()
	annotationChange.Annotations = map[string]string{"tinkerbell.org/refresh-inventory": "true"}

	tests := map[string]struct {
		newMachine *bmc.Machine
		want       bool
	}{
		"status-only update is skipped": {newMachine: statusOnly, want: false},
		"spec update reconciles":        {newMachine: specChange, want: true},
		"annotation update reconciles":  {newMachine: annotationChange, want: true},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			if got := filter.Update(event.UpdateEvent{ObjectOld: old, ObjectNew: tt.newMachine}); got != tt.want {
				t.Fatalf("expected Update to return %v, got %v", tt.want, got)
			}
		})
	}

	t.Run("create reconciles", func(t *testing.T) {
		if !filter.Create(event.CreateEvent{Object: old}) {
			t.Fatal("expected Create to return true")
		}
	})

	t.Run("delete reconciles", func(t *testing.T) {
		if !filter.Delete(event.DeleteEvent{Object: old}) {
			t.Fatal("expected Delete to return true")
		}
	})

	t.Run("generic reconciles", func(t *testing.T) {
		if !filter.Generic(event.GenericEvent{Object: old}) {
			t.Fatal("expected Generic to return true")
		}
	})
}

func createMachineWithRPC(secret *corev1.Secret) *bmc.Machine {
	machine := &bmc.Machine{
		TypeMeta: metav1.TypeMeta{
			APIVersion: bmc.GroupVersion.String(),
			Kind:       "Machine",
		},
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-bm",
			Namespace: "test-namespace",
		},
		Spec: bmc.MachineSpec{
			Connection: bmc.Connection{
				Host:        "127.1.1.1",
				InsecureTLS: false,
				ProviderOptions: &bmc.ProviderOptions{
					RPC: &bmc.RPCOptions{
						ConsumerURL: "http://127.0.0.1:7777",
					},
				},
			},
		},
	}

	if secret != nil {
		machine.Spec.Connection.ProviderOptions.RPC.HMAC = &bmc.HMACOpts{
			Secrets: bmc.HMACSecrets{
				"sha256": []corev1.SecretReference{
					{
						Name:      secret.Name,
						Namespace: secret.Namespace,
					},
				},
			},
		}
	}

	return machine
}

func createMachine() *bmc.Machine {
	return &bmc.Machine{
		TypeMeta: metav1.TypeMeta{
			APIVersion: bmc.GroupVersion.String(),
			Kind:       "Machine",
		},
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-bm",
			Namespace: "test-namespace",
		},
		Spec: bmc.MachineSpec{
			Connection: bmc.Connection{
				Host: "0.0.0.0",
				Port: 623,
				AuthSecretRef: corev1.SecretReference{
					Name:      "test-bm-auth",
					Namespace: "test-namespace",
				},
				InsecureTLS: false,
				ProviderOptions: &bmc.ProviderOptions{
					Redfish: &bmc.RedfishOptions{
						Port: 443,
					},
				},
			},
		},
	}
}

// withoutSecretNamespaces clears the namespace of every Secret reference in the Machine's Connection.
func withoutSecretNamespaces(machine *bmc.Machine) *bmc.Machine {
	clearSecretNamespaces(&machine.Spec.Connection)
	return machine
}

// clearSecretNamespaces clears the namespace of every Secret reference in conn.
func clearSecretNamespaces(conn *bmc.Connection) {
	conn.AuthSecretRef.Namespace = ""
	if conn.ProviderOptions != nil && conn.ProviderOptions.RPC != nil && conn.ProviderOptions.RPC.HMAC != nil {
		for _, refs := range conn.ProviderOptions.RPC.HMAC.Secrets {
			for i := range refs {
				refs[i].Namespace = ""
			}
		}
	}
}

func createSecret() *corev1.Secret {
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: "test-namespace",
			Name:      "test-bm-auth",
		},
		Data: map[string][]byte{
			"username": []byte("test"),
			"password": []byte("test"),
		},
	}
}

func createHMACSecret() *corev1.Secret {
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: "test-namespace",
			Name:      "test-bm-hmac",
		},
		Data: map[string][]byte{
			"secret": []byte("superSecret1"),
		},
	}
}
