package controller

import (
	v1alpha2 "github.com/tinkerbell/tinkerbell/api/v1alpha2/tinkerbell"
	"github.com/tinkerbell/tinkerbell/tink/controller/internal/workflow"
)

// CheckWorkflowTemplates reports what keeps the Tink controller from rendering the spec of wf
// whatever its Hardware and its references are: a template that does not parse, or templates that
// refer to each other in a cycle. The error is a *render.FieldError or a *render.CycleError. A
// Workflow created through v1alpha1, which is rendered from its Template, is not checked.
func CheckWorkflowTemplates(wf *v1alpha2.Workflow) error {
	return workflow.CheckWorkflow(wf)
}

// CheckTaskTemplates reports what keeps the Tink controller from rendering the spec of task whatever
// the Workflow that runs it: a template that does not parse, or templates that refer to each other in
// a cycle. The error is a *render.FieldError or a *render.CycleError.
func CheckTaskTemplates(task *v1alpha2.Task) error {
	return workflow.CheckTask(task)
}
