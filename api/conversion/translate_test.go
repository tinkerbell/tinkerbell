package conversion

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/tinkerbell/tinkerbell/api/internal/convert"

	"github.com/google/go-cmp/cmp"
	v1alpha1 "github.com/tinkerbell/tinkerbell/api/v1alpha1/tinkerbell"
	v1alpha2 "github.com/tinkerbell/tinkerbell/api/v1alpha2/tinkerbell"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func TestTemplateTaskNames(t *testing.T) {
	c := &TemplateConversion{Tasks: []TemplateTask{{Name: "OS Install"}, {Name: "os install"}, {Name: "!!"}}}
	got := TemplateTaskNames("tpl", c)
	if d := cmp.Diff([]string{"tpl-os-install", "tpl-os-install-2", "tpl-2"}, got); d != "" {
		t.Errorf("(-want +got):\n%s", d)
	}
}

func TestWorkflowRuleSetToPolicy(t *testing.T) {
	tpl := `version: "0.1"
name: enroll
global_timeout: 1800
tasks:
  - name: inventory
    worker: "{{.device_id}}"
    actions:
      - name: report
        image: quay.io/x/report
        environment:
          SITE: "{{ .site }}"
`
	c, err := ConvertTemplate(tpl, testFuncs())
	if err != nil {
		t.Fatal(err)
	}
	rs := &v1alpha1.WorkflowRuleSet{
		ObjectMeta: metav1.ObjectMeta{Name: "enroll", Namespace: "tink"},
		Spec: v1alpha1.WorkflowRuleSetSpec{
			Rules: []string{`{"cpu":{"totalCores":[{"numeric":[">=",8]}]}}`, `{"networkInterfaces":{"mac":[{"prefix":"52:54"}]}}`},
			Workflow: v1alpha1.WorkflowRuleSetWorkflow{
				AddAttributes: true,
				Template:      v1alpha1.TemplateConfig{Ref: "enroll", AgentValue: "device_id", KVs: map[string]string{"site": "lab"}},
			},
		},
	}
	p, err := WorkflowRuleSetToPolicy(rs, c)
	if err != nil {
		t.Fatal(err)
	}
	r := p.Spec.WorkflowAutoCreation.Rules[0]
	if p.Name != "enroll" || p.Namespace != "tink" || !r.Config.AddAttributes || convert.Deref(r.Config.TimeoutSeconds) != 1800 {
		t.Errorf("policy: %+v", p)
	}
	if r.Config.Vars["site"] != "lab" || r.Config.Tasks[0].Name != "inventory" || r.Config.Tasks[0].TaskRef != (v1alpha2.SimpleReference{Name: "enroll-inventory"}) {
		t.Errorf("workflow config: %+v", r.Config)
	}
	// The rules are the same Quamina patterns over the v1alpha2 attributes: a network interface's
	// mac is a port's.
	wantRules := []string{`{"cpu":{"totalCores":[{"numeric":[">=",8]}]}}`, `{"networkInterfaces":{"ports":{"mac":[{"prefix":"52:54"}]}}}`}
	for i, want := range wantRules {
		got := p.Spec.WorkflowAutoCreation.Rules[i].AttributesPattern.Raw
		if !jsonEqual(t, want, string(got)) {
			t.Errorf("rule %d: got %s, want %s", i, got, want)
		}
	}

	rs.Spec.Rules = []string{`{"cpu":{"vendorString":["x"]}}`}
	if _, err := WorkflowRuleSetToPolicy(rs, c); !IsNotConvertible(err) {
		t.Errorf("unknown attribute: want NotConvertibleError, got %v", err)
	}
	rs.Spec.Rules = []string{`{"cpu":{"processors":{"id":[0]}}}`}
	p, err = WorkflowRuleSetToPolicy(rs, c)
	if err != nil {
		t.Fatal(err)
	}
	if got := p.Spec.WorkflowAutoCreation.Rules[0].AttributesPattern.Raw; !jsonEqual(t, `{"cpu":{"sockets":{"slot":["0"]}}}`, string(got)) {
		t.Errorf("processor id: got %s, want a string slot", got)
	}
	rs.Spec.Rules = nil
	rs.Spec.Workflow.Template.AgentValue = "other"
	if _, err := WorkflowRuleSetToPolicy(rs, c); !IsNotConvertible(err) {
		t.Errorf("worker is not the agent: want NotConvertibleError, got %v", err)
	}
}

func jsonEqual(t *testing.T, a, b string) bool {
	t.Helper()
	var x, y any
	if err := json.Unmarshal([]byte(a), &x); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(b), &y); err != nil {
		t.Fatal(err)
	}
	return cmp.Equal(x, y)
}

func TestWorkflowRuleSetToPolicySplitsOR(t *testing.T) {
	c := &TemplateConversion{Tasks: []TemplateTask{{Name: "inventory", WorkerKey: "device_id"}}}
	rs := &v1alpha1.WorkflowRuleSet{
		ObjectMeta: metav1.ObjectMeta{Name: "enroll", Namespace: "tink"},
		Spec: v1alpha1.WorkflowRuleSetSpec{
			Rules:    []string{`{"cpu":{"totalCores":[8]}}`, `{"memory":{"totalBytes":[1024]}}`},
			Workflow: v1alpha1.WorkflowRuleSetWorkflow{Template: v1alpha1.TemplateConfig{Ref: "enroll", AgentValue: "device_id"}},
		},
	}
	p, err := WorkflowRuleSetToPolicy(rs, c)
	if err != nil {
		t.Fatal(err)
	}
	rules := p.Spec.WorkflowAutoCreation.Rules
	if len(rules) != 2 {
		t.Fatalf("want one Policy rule per OR pattern, got %d", len(rules))
	}
	for i, r := range rules {
		if want := fmt.Sprintf("enroll-%d", i); r.Name != want || r.Priority != 0 {
			t.Errorf("rule %d: name %q priority %d, want %q and 0", i, r.Name, r.Priority, want)
		}
	}
	if !jsonEqual(t, `{"cpu":{"totalCores":[8]}}`, string(rules[0].AttributesPattern.Raw)) || !jsonEqual(t, `{"memory":{"totalBytes":[1024]}}`, string(rules[1].AttributesPattern.Raw)) {
		t.Errorf("patterns: %s %s", rules[0].AttributesPattern.Raw, rules[1].AttributesPattern.Raw)
	}
}

// replacedTemplate returns the conversion of a Template of two tasks, one whose worker is a
// hardwareMap key and one whose worker is literal, and the Tasks that replace it, among Tasks of
// the namespace that have nothing to do with it.
func replacedTemplate(t *testing.T) (*TemplateConversion, []v1alpha2.Task) {
	t.Helper()
	c, err := ConvertTemplate(`version: "0.1"
name: provision
global_timeout: 900
tasks:
  - name: OS Install
    worker: "{{.device_1}}"
    actions:
      - name: stream
        image: quay.io/x/image2disk
        environment:
          DEST_DISK: "{{ index .Hardware.Disks 0 }}"
  - name: reboot
    worker: "52:54:00:00:00:01"
    actions:
      - name: kexec
        image: quay.io/x/kexec
`, testFuncs())
	if err != nil {
		t.Fatal(err)
	}
	tasks := TemplateTasks(&v1alpha1.Template{ObjectMeta: metav1.ObjectMeta{Name: "provision", Namespace: "tink"}}, c)
	return c, append([]v1alpha2.Task{
		{ObjectMeta: metav1.ObjectMeta{Name: "own", Namespace: "tink"}},
		{ObjectMeta: metav1.ObjectMeta{Name: "other-reboot", Namespace: "tink", Annotations: map[string]string{AnnotationTemplate: "other", AnnotationTemplateTask: `{"name":"reboot","index":0,"of":1}`}}},
	}, tasks[1], tasks[0])
}

// TestTemplateFromTasks: the Tasks of a Template hold all of it, so that they stand for it once it is
// deleted.
func TestTemplateFromTasks(t *testing.T) {
	want, tasks := replacedTemplate(t)

	got, names, err := TemplateFromTasks("provision", tasks)
	if err != nil {
		t.Fatal(err)
	}
	if d := cmp.Diff(want, got, cmpOpts...); d != "" {
		t.Errorf("the Template as its Tasks hold it (-converted +from tasks):\n%s", d)
	}
	if d := cmp.Diff([]string{"provision-os-install", "provision-reboot"}, names); d != "" {
		t.Errorf("task names, in the Template's order (-want +got):\n%s", d)
	}
	if got.GlobalTimeout != 900 || got.Tasks[0].WorkerKey != "device_1" || got.Tasks[1].Worker != "52:54:00:00:00:01" {
		t.Errorf("timeout %d, workers %+v: want what the Template said", got.GlobalTimeout, got.Tasks)
	}

	// The conversion is a copy: changing it does not change the Tasks.
	got.Tasks[0].Spec.Actions[0].Name = "changed"
	if tasks[3].Spec.Actions[0].Name != "stream" {
		t.Error("the conversion shares its actions with the Tasks")
	}
}

func TestTemplateFromTasksOfNoTemplate(t *testing.T) {
	_, tasks := replacedTemplate(t)
	for _, name := range []string{"absent", ""} {
		got, names, err := TemplateFromTasks(name, tasks)
		if got != nil || names != nil || err != nil {
			t.Errorf("TemplateFromTasks(%q) = %v, %v, %v; want nothing: no Task follows it", name, got, names, err)
		}
	}
}

// TestTemplateFromTasksIncomplete: Tasks that are not all of the Template's do not stand for it.
func TestTemplateFromTasksIncomplete(t *testing.T) {
	for name, tt := range map[string]struct {
		change func(tasks []v1alpha2.Task) []v1alpha2.Task
		want   string
	}{
		"one deleted": {
			change: func(tasks []v1alpha2.Task) []v1alpha2.Task { return tasks[:3] },
			want:   `template "provision" was replaced by 2 Tasks, of which 1 are left`,
		},
		"the first deleted": {
			change: func(tasks []v1alpha2.Task) []v1alpha2.Task { return append(tasks[:2:2], tasks[3]) },
			want:   `template "provision" was replaced by 2 Tasks, of which 1 are left`,
		},
		"one taken over": {
			change: func(tasks []v1alpha2.Task) []v1alpha2.Task {
				tasks[2].Annotations = nil
				return tasks
			},
			want: `template "provision" was replaced by 2 Tasks, of which 1 are left`,
		},
		"one said to be of the template by hand": {
			change: func(tasks []v1alpha2.Task) []v1alpha2.Task {
				tasks[0].Annotations = map[string]string{AnnotationTemplate: "provision"}
				return tasks
			},
			want: `task "own" follows template "provision" but its tinkerbell.org/v1alpha1-template-task annotation does not say which of its tasks it is`,
		},
		"one that says nothing readable": {
			change: func(tasks []v1alpha2.Task) []v1alpha2.Task {
				tasks[2].Annotations[AnnotationTemplateTask] = "second"
				return tasks
			},
			want: `task "provision-reboot" follows template "provision" but its tinkerbell.org/v1alpha1-template-task annotation does not say which of its tasks it is`,
		},
		"the same task twice": {
			change: func(tasks []v1alpha2.Task) []v1alpha2.Task {
				tasks[0].Annotations = copyMap(tasks[2].Annotations)
				return tasks
			},
			want: `template "provision" was replaced by 2 Tasks, of which 3 are left`,
		},
	} {
		t.Run(name, func(t *testing.T) {
			_, tasks := replacedTemplate(t)
			got, names, err := TemplateFromTasks("provision", tt.change(tasks))
			if got != nil || names != nil {
				t.Errorf("TemplateFromTasks() = %v, %v; want nothing", got, names)
			}
			if !IsNotConvertible(err) || !strings.Contains(err.Error(), tt.want) {
				t.Errorf("TemplateFromTasks() error = %v, want not convertible: %s", err, tt.want)
			}
		})
	}
}
