package main

import (
	"context"
	"fmt"

	v1alpha2 "github.com/tinkerbell/tinkerbell/api/v1alpha2/tinkerbell"
	bmcv1alpha2 "github.com/tinkerbell/tinkerbell/api/v1alpha2/tinkerbell/bmc"
	"github.com/tinkerbell/tinkerbell/pkg/webhooks"
	ctrl "sigs.k8s.io/controller-runtime"
)

// setupWebhooks registers the webhooks of the Tinkerbell API with the webhook server of mgr: for each
// kind its validation, when it has one, and its conversion, when it has more than one version. No kind
// has a default to set (see the webhooks package).
//
// The conversion is what the API server calls to serve v1alpha1 Hardware, Workflows and Jobs, which
// are stored as v1alpha2. The validations are called only where a ValidatingWebhookConfiguration
// names them, which the Helm chart installs.
func setupWebhooks(ctx context.Context, mgr ctrl.Manager) error {
	// The Hardware validation reads the Hardware there is from the cache of mgr, by MAC address.
	if err := webhooks.IndexHardware(ctx, mgr.GetFieldIndexer()); err != nil {
		return err
	}
	if err := ctrl.NewWebhookManagedBy(mgr, &v1alpha2.Hardware{}).
		WithValidator(&webhooks.Hardware{Reader: mgr.GetClient()}).
		WithConverter(webhooks.NewHardwareConverter()).
		Complete(); err != nil {
		return fmt.Errorf("unable to setup Hardware webhook: %w", err)
	}

	if err := ctrl.NewWebhookManagedBy(mgr, &v1alpha2.Workflow{}).
		WithValidator(&webhooks.Workflow{}).
		WithConverter(webhooks.NewWorkflowConverter()).
		Complete(); err != nil {
		return fmt.Errorf("unable to setup Workflow webhook: %w", err)
	}

	// A Job is all its schema says: it has a conversion alone.
	if err := ctrl.NewWebhookManagedBy(mgr, &bmcv1alpha2.Job{}).
		WithConverter(webhooks.NewJobConverter()).
		Complete(); err != nil {
		return fmt.Errorf("unable to setup Job webhook: %w", err)
	}

	// Task and Policy are v1alpha2 alone, so they have no converter.
	if err := ctrl.NewWebhookManagedBy(mgr, &v1alpha2.Task{}).
		WithValidator(&webhooks.Task{}).
		Complete(); err != nil {
		return fmt.Errorf("unable to setup Task webhook: %w", err)
	}

	if err := ctrl.NewWebhookManagedBy(mgr, &v1alpha2.Policy{}).
		WithValidator(&webhooks.Policy{}).
		Complete(); err != nil {
		return fmt.Errorf("unable to setup Policy webhook: %w", err)
	}

	return nil
}
