package conversion

import (
	"testing"

	v1alpha2 "github.com/tinkerbell/tinkerbell/api/v1alpha2/tinkerbell"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func TestCompat(t *testing.T) {
	template := map[string]string{AnnotationTemplate: "tpl"}
	ref := &v1alpha2.SimpleReference{Name: "task"}
	tests := map[string]struct {
		annotations map[string]string
		tasks       []v1alpha2.WorkflowTask
		want        bool
	}{
		"created through v1alpha1 and names a Template": {template, []v1alpha2.WorkflowTask{{}}, true},
		"names a Template, no tasks yet":                {template, nil, true},
		"names a Template but a task references a Task": {template, []v1alpha2.WorkflowTask{{}, {TaskRef: ref}}, false},
		"created through v1alpha2":                      {nil, []v1alpha2.WorkflowTask{{}}, false},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			wf := &v1alpha2.Workflow{ObjectMeta: metav1.ObjectMeta{Annotations: tt.annotations}}
			wf.Spec.Tasks = tt.tasks
			if got := Compat(wf); got != tt.want {
				t.Errorf("Compat() = %v, want %v", got, tt.want)
			}
		})
	}
}
