package conversion

import v1alpha2 "github.com/tinkerbell/tinkerbell/api/v1alpha2/tinkerbell"

// Compat reports whether wf runs in v1alpha1 compatibility mode: it was created through v1alpha1
// and names a Template (AnnotationTemplate), and no task references a Task. The Tink controller
// renders such a Workflow from its Template when it starts.
func Compat(wf *v1alpha2.Workflow) bool {
	if wf.Annotations[AnnotationTemplate] == "" {
		return false
	}
	for _, t := range wf.Spec.Tasks {
		if t.TaskRef != nil {
			return false
		}
	}
	return true
}
