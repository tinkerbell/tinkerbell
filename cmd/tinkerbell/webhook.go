package main

import (
	"crypto/tls"
	"fmt"

	"github.com/go-logr/logr"
	bmcv1alpha1 "github.com/tinkerbell/tinkerbell/api/v1alpha1/bmc"
	v1alpha1 "github.com/tinkerbell/tinkerbell/api/v1alpha1/tinkerbell"
	v1alpha2 "github.com/tinkerbell/tinkerbell/api/v1alpha2/tinkerbell"
	bmcv1alpha2 "github.com/tinkerbell/tinkerbell/api/v1alpha2/tinkerbell/bmc"
	"github.com/tinkerbell/tinkerbell/cmd/tinkerbell/flag"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/rest"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
	"sigs.k8s.io/controller-runtime/pkg/webhook"
)

// newWebhookManager returns a manager that serves the CRD conversion webhook. The API server
// calls it to serve v1alpha1 Hardware, Workflows and Jobs, which are stored as v1alpha2.
func newWebhookManager(cfg *rest.Config, log logr.Logger, c flag.WebhookConfig) (manager.Manager, error) {
	scheme, err := webhookScheme()
	if err != nil {
		return nil, err
	}
	mgr, err := ctrl.NewManager(cfg, ctrl.Options{
		Scheme:                 scheme,
		Logger:                 log,
		Metrics:                metricsserver.Options{BindAddress: "0"},
		HealthProbeBindAddress: "0",
		WebhookServer: webhook.NewServer(webhook.Options{
			Port:    c.Port,
			CertDir: c.CertPath,
			// HTTP/2 is off because of its stream cancellation and rapid reset vulnerabilities.
			TLSOpts: []func(*tls.Config){func(t *tls.Config) { t.NextProtos = []string{"http/1.1"} }},
		}),
	})
	if err != nil {
		return nil, err
	}
	// A kind is converted when its hub, the v1alpha2 type, is registered.
	if err := ctrl.NewWebhookManagedBy(mgr, &v1alpha2.Hardware{}).Complete(); err != nil {
		return nil, fmt.Errorf("registering the Hardware webhook: %w", err)
	}
	if err := ctrl.NewWebhookManagedBy(mgr, &v1alpha2.Workflow{}).Complete(); err != nil {
		return nil, fmt.Errorf("registering the Workflow webhook: %w", err)
	}
	if err := ctrl.NewWebhookManagedBy(mgr, &bmcv1alpha2.Job{}).Complete(); err != nil {
		return nil, fmt.Errorf("registering the Job webhook: %w", err)
	}
	return mgr, nil
}

// webhookScheme returns a scheme with both versions of the Tinkerbell API, which is what makes a
// kind convertible.
func webhookScheme() (*runtime.Scheme, error) {
	scheme := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{v1alpha1.AddToScheme, bmcv1alpha1.AddToScheme, v1alpha2.AddToScheme, bmcv1alpha2.AddToScheme} {
		if err := add(scheme); err != nil {
			return nil, err
		}
	}
	return scheme, nil
}
