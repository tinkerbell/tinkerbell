package workflow

import (
	"fmt"

	v1alpha2 "github.com/tinkerbell/tinkerbell/api/v1alpha2/tinkerbell"
	"github.com/tinkerbell/tinkerbell/pkg/template/funcmap"
	"github.com/tinkerbell/tinkerbell/pkg/template/render"
	"github.com/tinkerbell/tinkerbell/tink/internal/engine"
	"k8s.io/apimachinery/pkg/runtime"
)

// CheckWorkflow reports what keeps the spec of wf from being rendered whatever its Hardware and its
// references are: a template that does not parse, or templates that refer to each other in a cycle.
// It selects and parses what workflowDoc renders. The error is a *render.FieldError or a
// *render.CycleError.
//
// A Workflow created through v1alpha1 is rendered from its Template (see renderCompat) and never
// from its spec, so nothing in its spec is a template, and it is not checked.
func CheckWorkflow(wf *v1alpha2.Workflow) error {
	if engine.Compat(wf) {
		return nil
	}
	doc, err := runtime.DefaultUnstructuredConverter.ToUnstructured(wf)
	if err != nil {
		return fmt.Errorf("converting workflow to template data: %w", err)
	}
	return render.Check(doc,
		render.WithSelfKey(templateDataWorkflow),
		render.WithFuncs(funcmap.New()),
		render.WithSkip(skipWorkflowPath),
	)
}

// CheckTask reports what keeps the spec of task from being rendered whatever the Workflow that runs
// it: a template that does not parse, or templates that refer to each other in a cycle. It selects
// and parses what renderTask renders. The error is a *render.FieldError or a *render.CycleError.
func CheckTask(task *v1alpha2.Task) error {
	doc, err := runtime.DefaultUnstructuredConverter.ToUnstructured(task)
	if err != nil {
		return fmt.Errorf("converting task to template data: %w", err)
	}
	return render.Check(doc,
		render.WithSelfKey(templateDataTask),
		render.WithFuncs(funcmap.New()),
		render.WithSkip(skipTaskPath),
	)
}
