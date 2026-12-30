package workflow

import (
	"errors"
	"testing"

	"github.com/google/go-cmp/cmp"

	"github.com/tinkerbell/tinkerbell/api/conversion"
	v1alpha2 "github.com/tinkerbell/tinkerbell/api/v1alpha2/tinkerbell"
	"github.com/tinkerbell/tinkerbell/pkg/template/render"
)

// checkError tells what a check returned: the field of a template that does not parse, a cycle, or nothing.
func checkError(t *testing.T, err error, wantField string, wantCycle bool) {
	t.Helper()
	var fieldErr *render.FieldError
	switch {
	case wantField != "":
		if !errors.As(err, &fieldErr) || fieldErr.Path != wantField {
			t.Errorf("error = %v, want a FieldError of %s", err, wantField)
		}
	case wantCycle:
		if !errors.Is(err, render.ErrReferenceCycle) {
			t.Errorf("error = %v, want a reference cycle", err)
		}
	case err != nil:
		t.Errorf("error = %v, want none", err)
	}
}

func TestCheckWorkflow(t *testing.T) {
	tests := map[string]struct {
		change    func(wf *v1alpha2.Workflow)
		wantField string
		wantCycle bool
	}{
		"templates that parse": {change: func(*v1alpha2.Workflow) {}},
		// Whether it renders depends on the Hardware and the references, which are not there yet.
		"a template that cannot render": {change: func(wf *v1alpha2.Workflow) {
			wf.Spec.Vars["k"] = "{{ .hardware.spec.nothing.there }}"
		}},
		"a template that does not parse": {
			change:    func(wf *v1alpha2.Workflow) { wf.Spec.Vars["k"] = "{{ .hardware.spec.agent.id " },
			wantField: "spec.vars.k",
		},
		// The functions are those the Workflow is rendered with.
		"a function of the renderer": {change: func(wf *v1alpha2.Workflow) {
			wf.Spec.Vars["k"] = `{{ .hardware.spec.agent.id | replace ":" "-" }}`
		}},
		"a function that is not there": {
			change:    func(wf *v1alpha2.Workflow) { wf.Spec.Tasks[0].Env["SHARED"] = "{{ nosuchfunction 1 }}" },
			wantField: "spec.tasks[0].env.SHARED",
		},
		"templates that refer to each other": {
			change: func(wf *v1alpha2.Workflow) {
				wf.Spec.Vars["a"] = "{{ .workflow.spec.vars.b }}"
				wf.Spec.Vars["b"] = "{{ .workflow.spec.vars.a }}"
			},
			wantCycle: true,
		},
		// What the Workflow does not render is not a template, whatever it looks like.
		"the target of a task": {change: func(wf *v1alpha2.Workflow) { wf.Spec.Tasks[1].Target.AgentID = "{{ .a " }},
		"a reference":          {change: func(wf *v1alpha2.Workflow) { wf.Spec.References["cfg"] = v1alpha2.Reference{Name: "{{ .a "} }},
		"the metadata":         {change: func(wf *v1alpha2.Workflow) { wf.Annotations = map[string]string{"note": "{{ .a "} }},
		"the status": {change: func(wf *v1alpha2.Workflow) {
			wf.Status.Tasks = []v1alpha2.WorkflowTaskStatus{{AgentID: "{{ .a "}}
		}},
		// A Workflow created through v1alpha1 is rendered from its Template: its vars are its hardwareMap.
		"a Workflow of a Template": {change: func(wf *v1alpha2.Workflow) {
			wf.Annotations = map[string]string{conversion.AnnotationTemplate: "tmpl"}
			wf.Spec.Tasks = nil
			wf.Spec.Vars["device_1"] = "{{ .a "
		}},
		"a Workflow of a Template that runs Tasks": {
			change: func(wf *v1alpha2.Workflow) {
				wf.Annotations = map[string]string{conversion.AnnotationTemplate: "tmpl"}
				wf.Spec.Vars["device_1"] = "{{ .a "
			},
			wantField: "spec.vars.device_1",
		},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			wf := nativeWorkflow()
			tt.change(wf)
			before := wf.DeepCopy()
			checkError(t, CheckWorkflow(wf), tt.wantField, tt.wantCycle)
			if diff := cmp.Diff(before, wf); diff != "" {
				t.Errorf("the Workflow changed (-before +after):\n%s", diff)
			}
		})
	}
}

func TestCheckTask(t *testing.T) {
	tests := map[string]struct {
		change    func(task *v1alpha2.Task)
		wantField string
		wantCycle bool
	}{
		"templates that parse": {change: func(*v1alpha2.Task) {}},
		"a template that cannot render": {change: func(task *v1alpha2.Task) {
			task.Spec.Actions[0].Image = "{{ .workflow.spec.vars.nothing }}"
		}},
		"a function of the renderer": {change: func(task *v1alpha2.Task) {
			task.Spec.Actions[0].Args[1] = `echo {{ .task.spec.vars.x | replace ":" "-" }}`
		}},
		"a function that is not there": {
			change:    func(task *v1alpha2.Task) { task.Spec.Actions[0].Args[1] = "{{ nosuchfunction 1 }}" },
			wantField: "spec.actions[0].args[1]",
		},
		"an argument that does not parse": {
			change:    func(task *v1alpha2.Task) { task.Spec.Actions[0].Args[1] = "echo {{ .task.spec.vars.x " },
			wantField: "spec.actions[0].args[1]",
		},
		"a condition that does not parse": {
			change:    func(task *v1alpha2.Task) { task.Spec.Actions[0].If = `{{ eq .hardware.spec.agent.id "a" ` },
			wantField: "spec.actions[0].if",
		},
		"templates that refer to each other": {
			change: func(task *v1alpha2.Task) {
				task.Spec.Vars["a"] = "{{ .task.spec.vars.b }}"
				task.Spec.Vars["b"] = "{{ .task.spec.vars.a }}"
			},
			wantCycle: true,
		},
		"a reference":  {change: func(task *v1alpha2.Task) { task.Spec.References["r"] = v1alpha2.Reference{Name: "{{ .a "} }},
		"the metadata": {change: func(task *v1alpha2.Task) { task.Labels = map[string]string{"note": "{{ .a "} }},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			task, ok := nativeTasks()[0].(*v1alpha2.Task)
			if !ok {
				t.Fatal("the first native task is not a Task")
			}
			tt.change(task)
			before := task.DeepCopy()
			checkError(t, CheckTask(task), tt.wantField, tt.wantCycle)
			if diff := cmp.Diff(before, task); diff != "" {
				t.Errorf("the Task changed (-before +after):\n%s", diff)
			}
		})
	}
}
