package webhooks

import (
	"context"

	v1alpha2 "github.com/tinkerbell/tinkerbell/api/v1alpha2/tinkerbell"
	"github.com/tinkerbell/tinkerbell/tink/controller"
	"k8s.io/apimachinery/pkg/api/equality"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"
)

// Task validates Tasks: the templates of the spec parse, and do not refer to each other in a cycle.
//
// The Tink controller renders a Task for each Workflow that runs it, and fails the Workflow when a
// template of the Task does not parse. That is known when the Task is written, whatever the Workflow,
// so it is rejected then. Whether a template renders, which depends on the Workflow, its Hardware and
// the references, is not checked.
//
// On an update the spec is checked when the update changes it, so that a Task that was written before
// this validation existed can still have its metadata written.
type Task struct{}

var _ admission.Validator[*v1alpha2.Task] = &Task{}

// +kubebuilder:webhook:verbs=create;update,path=/validate-tinkerbell-org-v1alpha2-task,mutating=false,failurePolicy=fail,matchPolicy=Equivalent,groups=tinkerbell.org,resources=tasks,versions=v1alpha2,name=validation.task.tinkerbell.org,sideEffects=None,admissionReviewVersions=v1

// ValidateCreate implements admission.Validator.
func (*Task) ValidateCreate(_ context.Context, task *v1alpha2.Task) (admission.Warnings, error) {
	return nil, validateTask(task)
}

// ValidateUpdate implements admission.Validator.
func (*Task) ValidateUpdate(_ context.Context, oldTask, newTask *v1alpha2.Task) (admission.Warnings, error) {
	if equality.Semantic.DeepEqual(oldTask.Spec, newTask.Spec) {
		return nil, nil
	}
	return nil, validateTask(newTask)
}

// ValidateDelete implements admission.Validator.
func (*Task) ValidateDelete(context.Context, *v1alpha2.Task) (admission.Warnings, error) {
	return nil, nil
}

func validateTask(task *v1alpha2.Task) error {
	return invalid(v1alpha2.GroupVersion.WithKind("Task").GroupKind(), task.Name, templateErrors(controller.CheckTaskTemplates(task)))
}
