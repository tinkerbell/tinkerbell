package controller_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	bmclib "github.com/bmc-toolbox/bmclib/v2"
	"github.com/go-logr/logr"
	"github.com/tinkerbell/tinkerbell/api/v1alpha1/bmc"
	bmcv2 "github.com/tinkerbell/tinkerbell/api/v1alpha2/tinkerbell/bmc"
	"github.com/tinkerbell/tinkerbell/rufio/internal/controller"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/rest"
	toolscache "k8s.io/client-go/tools/cache"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/cache/informertest"
	ctrlcontroller "sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllertest"
	"sigs.k8s.io/controller-runtime/pkg/event"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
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
			provider: &testProvider{ErrOpen: errors.New("failed to open connection")},
			secret:   createSecret(),
		},
		"fail on power get": {
			provider: &testProvider{ErrPowerStateGet: errors.New("failed to set power state")},
			secret:   createSecret(),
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

			_, err := reconciler.Reconcile(context.Background(), req)
			if !tt.shouldErr && err != nil {
				t.Fatalf("expected no error, got %v", err)
			}
			if tt.shouldErr && err == nil {
				t.Fatal("expected error, got nil")
			}
		})
	}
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

	labelChange := old.DeepCopy()
	labelChange.Labels = map[string]string{"rack": "a1"}

	tests := map[string]struct {
		newMachine *bmc.Machine
		want       bool
	}{
		"status-only update is skipped": {newMachine: statusOnly, want: false},
		"label-only update is skipped":  {newMachine: labelChange, want: false},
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

// TestMachineControllerSkipsStatusUpdates runs the Machine controller and checks that a
// status-only update doesn't contact the BMC. One worker handles updates in order, so if the
// controller acted on the status update, its BMC would be contacted before the other one.
func TestMachineControllerSkipsStatusUpdates(t *testing.T) {
	const statusHost, annotatedHost = "10.0.0.1", "10.0.0.2"

	statusMachine := createMachine()
	statusMachine.Name = "status"
	statusMachine.Spec.Connection.Host = statusHost

	annotatedMachine := createMachine()
	annotatedMachine.Name = "annotated"
	annotatedMachine.Spec.Connection.Host = annotatedHost

	client := newClientBuilder().WithObjects(statusMachine, annotatedMachine, createSecret()).Build()

	contacted := make(chan string, 2)
	connect := newTestClient(&testProvider{Powerstate: "on"})
	bmcClient := func(ctx context.Context, log logr.Logger, conn *bmcv2.Connection, creds controller.Credentials) (*bmclib.Client, error) {
		contacted <- conn.Host
		return connect(ctx, log, conn, creds)
	}

	informer := &watchedInformer{
		FakeInformer: controllertest.NewFakeInformer(controllertest.Synced),
		watched:      make(chan struct{}),
	}
	mgr, err := ctrl.NewManager(&rest.Config{}, ctrl.Options{
		Scheme:                 client.Scheme(),
		Metrics:                metricsserver.Options{BindAddress: "0"},
		HealthProbeBindAddress: "0",
		NewCache: func(*rest.Config, cache.Options) (cache.Cache, error) {
			return &informertest.FakeInformers{
				Scheme: client.Scheme(),
				InformersByGVK: map[schema.GroupVersionKind]toolscache.SharedIndexInformer{
					bmc.GroupVersion.WithKind("Machine"): informer,
				},
			}, nil
		},
	})
	if err != nil {
		t.Fatalf("creating manager: %v", err)
	}

	reconciler := controller.NewMachineReconciler(client, events.NewFakeRecorder(2), bmcClient, 0, 0, false)
	// Controller names must be unique in a process, which go test -count breaks.
	skipNameValidation := true
	opts := ctrlcontroller.Options{MaxConcurrentReconciles: 1, SkipNameValidation: &skipNameValidation}
	if err := reconciler.SetupWithManager(t.Context(), mgr, opts); err != nil {
		t.Fatalf("setting up the Machine controller: %v", err)
	}

	ctx, cancel := context.WithCancel(t.Context())
	stopped := make(chan error, 1)
	go func() { stopped <- mgr.Start(ctx) }()
	defer func() {
		cancel()
		if err := <-stopped; err != nil {
			t.Errorf("running manager: %v", err)
		}
	}()

	select {
	case <-informer.watched:
	case <-time.After(10 * time.Second):
		t.Fatal("the controller never watched Machines")
	}

	statusUpdate := statusMachine.DeepCopy()
	statusUpdate.Status.Power = bmc.Unknown
	informer.Update(statusMachine, statusUpdate)

	annotationUpdate := annotatedMachine.DeepCopy()
	annotationUpdate.Annotations = map[string]string{"tinkerbell.org/refresh-inventory": "true"}
	informer.Update(annotatedMachine, annotationUpdate)

	select {
	case got := <-contacted:
		if got != annotatedHost {
			t.Fatalf("expected only the annotated Machine's BMC %s to be contacted, got %s", annotatedHost, got)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the annotated Machine was never reconciled")
	}
}

// watchedInformer is a FakeInformer that closes watched once the controller has registered its
// event handler, so a test can send events without racing with the controller's start.
type watchedInformer struct {
	*controllertest.FakeInformer
	watched chan struct{}
}

func (i *watchedInformer) AddEventHandlerWithOptions(handler toolscache.ResourceEventHandler, opts toolscache.HandlerOptions) (toolscache.ResourceEventHandlerRegistration, error) {
	defer close(i.watched)
	return i.FakeInformer.AddEventHandlerWithOptions(handler, opts)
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

// A v1alpha2 connection reads its Secrets from the namespace of the object that holds it, so a
// Machine that names a Secret elsewhere cannot be connected to. Its status says so, instead of
// keeping what an earlier version reported, and it is not retried until it changes.
func TestMachineWithSecretInAnotherNamespace(t *testing.T) {
	bm := createMachine()
	bm.Spec.Connection.AuthSecretRef.Namespace = "elsewhere"
	bm.Status.Power = bmc.On
	bm.SetCondition(bmc.Contactable, bmc.ConditionTrue)
	cl := newClientBuilder().WithObjects(bm).Build()
	r := controller.NewMachineReconciler(cl, events.NewFakeRecorder(2), newTestClient(&testProvider{}), 0, 0, true)

	_, err := r.Reconcile(context.Background(), reconcile.Request{NamespacedName: types.NamespacedName{Namespace: bm.Namespace, Name: bm.Name}})
	if !errors.Is(err, reconcile.TerminalError(nil)) {
		t.Fatalf("Reconcile() error = %v, want a terminal error", err)
	}
	if strings.Contains(err.Error(), "template") {
		t.Errorf("Reconcile() error = %v: a Machine is not a template", err)
	}

	got := &bmc.Machine{}
	if err := cl.Get(context.Background(), types.NamespacedName{Namespace: bm.Namespace, Name: bm.Name}, got); err != nil {
		t.Fatal(err)
	}
	if got.Status.Power != bmc.Unknown {
		t.Errorf("powerState = %q, want %q", got.Status.Power, bmc.Unknown)
	}
	if len(got.Status.Conditions) != 1 || got.Status.Conditions[0].Type != bmc.Contactable ||
		got.Status.Conditions[0].Status != bmc.ConditionFalse || !strings.Contains(got.Status.Conditions[0].Message, "elsewhere/"+bm.Spec.Connection.AuthSecretRef.Name) {
		t.Errorf("conditions = %+v, want Contactable False naming the Secret", got.Status.Conditions)
	}
}
