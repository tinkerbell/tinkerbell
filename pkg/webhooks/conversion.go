package webhooks

import (
	"context"

	bmcv1alpha1 "github.com/tinkerbell/tinkerbell/api/v1alpha1/bmc"
	v1alpha1 "github.com/tinkerbell/tinkerbell/api/v1alpha1/tinkerbell"
	v1alpha2 "github.com/tinkerbell/tinkerbell/api/v1alpha2/tinkerbell"
	bmcv1alpha2 "github.com/tinkerbell/tinkerbell/api/v1alpha2/tinkerbell/bmc"
	"k8s.io/apimachinery/pkg/runtime"
	crconversion "sigs.k8s.io/controller-runtime/pkg/webhook/conversion"
)

// The converters of the kinds that have more than one version: v1alpha2 is the version the others
// are converted through, and v1alpha1 the one other there is. A converter that does not cover every
// version of its kind in the scheme fails when the webhook is registered, so a version cannot be
// added without its conversion.
//
// The conversions themselves are those of the v1alpha1 types (ConvertTo and ConvertFrom), which the
// controllers also call.

// NewHardwareConverter returns the constructor of the converter of Hardware.
func NewHardwareConverter() func(*runtime.Scheme) (crconversion.Converter, error) {
	return crconversion.NewHubSpokeConverter(
		&v1alpha2.Hardware{},
		crconversion.NewSpokeConverter(
			&v1alpha1.Hardware{},
			func(_ context.Context, hub *v1alpha2.Hardware, spoke *v1alpha1.Hardware) error {
				return spoke.ConvertFrom(hub)
			},
			func(_ context.Context, spoke *v1alpha1.Hardware, hub *v1alpha2.Hardware) error {
				return spoke.ConvertTo(hub)
			},
		),
	)
}

// NewWorkflowConverter returns the constructor of the converter of Workflows.
func NewWorkflowConverter() func(*runtime.Scheme) (crconversion.Converter, error) {
	return crconversion.NewHubSpokeConverter(
		&v1alpha2.Workflow{},
		crconversion.NewSpokeConverter(
			&v1alpha1.Workflow{},
			func(_ context.Context, hub *v1alpha2.Workflow, spoke *v1alpha1.Workflow) error {
				return spoke.ConvertFrom(hub)
			},
			func(_ context.Context, spoke *v1alpha1.Workflow, hub *v1alpha2.Workflow) error {
				return spoke.ConvertTo(hub)
			},
		),
	)
}

// NewJobConverter returns the constructor of the converter of bmc Jobs.
func NewJobConverter() func(*runtime.Scheme) (crconversion.Converter, error) {
	return crconversion.NewHubSpokeConverter(
		&bmcv1alpha2.Job{},
		crconversion.NewSpokeConverter(
			&bmcv1alpha1.Job{},
			func(_ context.Context, hub *bmcv1alpha2.Job, spoke *bmcv1alpha1.Job) error {
				return spoke.ConvertFrom(hub)
			},
			func(_ context.Context, spoke *bmcv1alpha1.Job, hub *bmcv1alpha2.Job) error {
				return spoke.ConvertTo(hub)
			},
		),
	)
}
