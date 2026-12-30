package conversion

import (
	"fmt"

	v1alpha1 "github.com/tinkerbell/tinkerbell/api/v1alpha1/tinkerbell"
	v1alpha2 "github.com/tinkerbell/tinkerbell/api/v1alpha2/tinkerbell"
)

// CreatedThroughV1Alpha1 reports whether hw was created through v1alpha1: the
// conversion left its v1alpha1 form in the AnnotationV1Alpha1 annotation. Only
// then does its v1alpha1 view hold all of its v1alpha1 data.
func CreatedThroughV1Alpha1(hw *v1alpha2.Hardware) bool {
	_, ok := hw.Annotations[AnnotationV1Alpha1]
	return ok
}

// V1Alpha1View returns the v1alpha1 view of hw, the form that readers written
// before v1alpha2 expect. hw is not modified.
func V1Alpha1View(hw *v1alpha2.Hardware) (*v1alpha1.Hardware, error) {
	old := &v1alpha1.Hardware{}
	if err := old.ConvertFrom(hw); err != nil {
		return nil, fmt.Errorf("convert hardware %s/%s to v1alpha1: %w", hw.Namespace, hw.Name, err)
	}
	return old, nil
}
