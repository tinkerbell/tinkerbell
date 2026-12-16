package main

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/go-logr/logr"
	v1alpha1 "github.com/tinkerbell/tinkerbell/api/v1alpha1/tinkerbell"
	v1alpha2 "github.com/tinkerbell/tinkerbell/api/v1alpha2/tinkerbell"
	"github.com/tinkerbell/tinkerbell/cmd/tinkerbell/flag"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/wait"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
)

// TestConversionWebhook serves the conversion webhook to a real API server, which has to call it
// to serve a Hardware in a version other than the one it was written in. Set KUBEBUILDER_ASSETS to
// the directory with the etcd and kube-apiserver binaries; without it the test is skipped.
func TestConversionWebhook(t *testing.T) {
	if os.Getenv("KUBEBUILDER_ASSETS") == "" {
		t.Skip("KUBEBUILDER_ASSETS is not set")
	}
	scheme, err := webhookScheme()
	if err != nil {
		t.Fatal(err)
	}
	// With the scheme, envtest points the CRDs of convertible kinds at a webhook served locally,
	// as the patches in crd/patches do in a cluster.
	env := &envtest.Environment{CRDInstallOptions: envtest.CRDInstallOptions{
		Paths:              []string{filepath.Join("..", "..", "crd", "bases")},
		ErrorIfPathMissing: true,
		Scheme:             scheme,
	}}
	cfg, err := env.Start()
	if err != nil {
		t.Fatalf("failed to start the API server: %v", err)
	}
	t.Cleanup(func() {
		if err := env.Stop(); err != nil {
			t.Errorf("failed to stop the API server: %v", err)
		}
	})

	served := env.WebhookInstallOptions
	mgr, err := newWebhookManager(cfg, logr.Discard(), flag.WebhookConfig{CertPath: served.LocalServingCertDir, Port: served.LocalServingPort})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	stopped := make(chan error, 1)
	go func() { stopped <- mgr.Start(ctx) }()
	t.Cleanup(func() {
		cancel()
		if err := <-stopped; err != nil {
			t.Errorf("the webhook manager failed: %v", err)
		}
	})

	c, err := client.New(cfg, client.Options{Scheme: scheme})
	if err != nil {
		t.Fatal(err)
	}
	const mac = "52:54:00:00:00:01"
	key := client.ObjectKey{Namespace: "default", Name: "machine"}
	old := &v1alpha1.Hardware{
		ObjectMeta: metav1.ObjectMeta{Namespace: key.Namespace, Name: key.Name},
		Spec:       v1alpha1.HardwareSpec{Interfaces: []v1alpha1.Interface{{DHCP: &v1alpha1.DHCP{MAC: mac}}}},
	}
	// Storing a v1alpha1 object takes the webhook, which is still starting.
	if err := wait.PollUntilContextTimeout(ctx, 200*time.Millisecond, 30*time.Second, true, func(ctx context.Context) (bool, error) {
		err = c.Create(ctx, old.DeepCopy())
		return err == nil, nil
	}); err != nil {
		t.Fatalf("failed to create a v1alpha1 Hardware: %v", err)
	}

	stored := &v1alpha2.Hardware{}
	if err := c.Get(ctx, key, stored); err != nil {
		t.Fatalf("failed to get the Hardware as v1alpha2: %v", err)
	}
	if _, ok := stored.Spec.NetworkInterfaces[mac]; !ok {
		t.Errorf("v1alpha2 network interfaces = %v, want one for %s", stored.Spec.NetworkInterfaces, mac)
	}

	back := &v1alpha1.Hardware{}
	if err := c.Get(ctx, key, back); err != nil {
		t.Fatalf("failed to get the Hardware as v1alpha1: %v", err)
	}
	if len(back.Spec.Interfaces) != 1 || back.Spec.Interfaces[0].DHCP == nil || back.Spec.Interfaces[0].DHCP.MAC != mac {
		t.Errorf("v1alpha1 interfaces = %+v, want the one it was created with", back.Spec.Interfaces)
	}
}
