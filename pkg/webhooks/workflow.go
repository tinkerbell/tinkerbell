package webhooks

import (
	"context"

	v1alpha2 "github.com/tinkerbell/tinkerbell/api/v1alpha2/tinkerbell"
	"github.com/tinkerbell/tinkerbell/tink/controller"
	"k8s.io/apimachinery/pkg/api/equality"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"
)

// Workflow validates Workflows: the templates of the spec parse, and do not refer to each other in a
// cycle.
//
// The Tink controller renders the spec of a Workflow when it starts it, and fails the Workflow when a
// template does not parse. That is known when the Workflow is written, whatever its Hardware and its
// references are, so it is rejected then. Whether a template renders, which depends on them, is not
// checked. A Workflow created through v1alpha1 is rendered from its Template and is not checked.
//
// On an update the spec is checked when the update changes it, so that a Workflow that was written
// before this validation existed can still have its metadata written.
type Workflow struct{}

var _ admission.Validator[*v1alpha2.Workflow] = &Workflow{}

// +kubebuilder:webhook:verbs=create;update,path=/validate-tinkerbell-org-v1alpha2-workflow,mutating=false,failurePolicy=fail,matchPolicy=Equivalent,groups=tinkerbell.org,resources=workflows,versions=v1alpha2,name=validation.workflow.tinkerbell.org,sideEffects=None,admissionReviewVersions=v1

// ValidateCreate implements admission.Validator.
func (*Workflow) ValidateCreate(_ context.Context, wf *v1alpha2.Workflow) (admission.Warnings, error) {
	return nil, validateWorkflow(wf)
}

// ValidateUpdate implements admission.Validator.
func (*Workflow) ValidateUpdate(_ context.Context, oldWF, newWF *v1alpha2.Workflow) (admission.Warnings, error) {
	if equality.Semantic.DeepEqual(oldWF.Spec, newWF.Spec) {
		return nil, nil
	}
	return nil, validateWorkflow(newWF)
}

// ValidateDelete implements admission.Validator.
func (*Workflow) ValidateDelete(context.Context, *v1alpha2.Workflow) (admission.Warnings, error) {
	return nil, nil
}

func validateWorkflow(wf *v1alpha2.Workflow) error {
	return invalid(v1alpha2.GroupVersion.WithKind("Workflow").GroupKind(), wf.Name, templateErrors(controller.CheckWorkflowTemplates(wf)))
}
