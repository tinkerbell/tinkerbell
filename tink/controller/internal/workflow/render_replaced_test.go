package workflow

import (
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	"github.com/tinkerbell/tinkerbell/api/conversion"
	v1alpha1 "github.com/tinkerbell/tinkerbell/api/v1alpha1/tinkerbell"
	v1alpha2 "github.com/tinkerbell/tinkerbell/api/v1alpha2/tinkerbell"
	"github.com/tinkerbell/tinkerbell/tink/controller/internal/translate"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// replacedTemplate has what the Tasks of a Template must carry for a Workflow to run them as it ran
// the Template: two tasks in order, a worker from the hardwareMap, actions that depend on it, and
// values from the hardwareMap and the Hardware.
const replacedTemplate = `version: "0.1"
name: debian
global_timeout: 1800
tasks:
  - name: "prepare disk"
    worker: "{{.device_1}}"
    volumes:
      - /dev:/dev
    actions:
      - name: "wipe"
        image: quay.io/tinkerbell/actions/wipe:latest
        timeout: 90
        environment:
          DISK: "{{ index .Hardware.Disks 0 }}"
          SITE: "{{ .site }}"
{{- if eq .mode "full" }}
      - name: "partition"
        image: quay.io/tinkerbell/actions/partition:latest
        timeout: 120
        command: ["partition", "{{ index .Hardware.Disks 0 }}", "{{ .site }}"]
{{- end }}
  - name: "install"
    worker: "{{.device_1}}"
    actions:
      - name: "stream"
        image: quay.io/tinkerbell/actions/image2disk:latest
        timeout: 600
        pid: host
        volumes:
          - /lib/firmware:/lib/firmware:ro
        environment:
          MODE: '{{ if eq .mode "full" }}everything{{ else }}image only{{ end }}'
`

func replacedHardware() *v1alpha1.Hardware {
	return &v1alpha1.Hardware{
		ObjectMeta: metav1.ObjectMeta{Name: "machine1", Namespace: "default"},
		Spec: v1alpha1.HardwareSpec{
			Disks:    []v1alpha1.Disk{{Device: "/dev/nvme0n1"}},
			Metadata: &v1alpha1.HardwareMetadata{Instance: &v1alpha1.MetadataInstance{Hostname: "node-1", ID: "aa:bb:cc:dd:ee:ff"}},
		},
	}
}

// TestRenderCompatFromTheTasksOfAReplacedTemplate: a Workflow created through v1alpha1 names a
// Template. Once the Template was replaced by its Tasks and deleted, the Workflow renders from the
// Tasks, to what it rendered from the Template.
func TestRenderCompatFromTheTasksOfAReplacedTemplate(t *testing.T) {
	text := replacedTemplate
	tpl := &v1alpha1.Template{ObjectMeta: metav1.ObjectMeta{Name: "debian", Namespace: "default"}, Spec: v1alpha1.TemplateSpec{Data: &text}}
	conv, err := translate.ConvertTemplate(tpl)
	if err != nil {
		t.Fatal(err)
	}
	tasks := conversion.TemplateTasks(tpl, conv)
	workflowWith := func(hardwareMap map[string]string) *v1alpha1.Workflow {
		return &v1alpha1.Workflow{
			ObjectMeta: metav1.ObjectMeta{Name: "workflow", Namespace: "default"},
			Spec:       v1alpha1.WorkflowSpec{HardwareRef: "machine1", TemplateRef: "debian", HardwareMap: hardwareMap},
		}
	}
	fromTasks := func(t *testing.T, wf *v1alpha1.Workflow, tasks []v1alpha2.Task) (*v1alpha2.Workflow, error) {
		t.Helper()
		b := GetFakeClientBuilder().WithObjects(v2(t, replacedHardware()))
		for i := range tasks {
			b = b.WithObjects(tasks[i].DeepCopy())
		}
		return renderCompatOf(t, &Reconciler{client: b.Build(), nowFunc: TestTime.Now, references: fakeReferences{}}, wf)
	}
	// IDs are made up for each rendering. An action of a Task keeps the condition it was kept for, as
	// it rendered ("true"); an action of a Template is there or is not.
	ignoreIDs := cmp.Options{
		cmpopts.IgnoreFields(v1alpha2.WorkflowTaskStatus{}, "ID"),
		cmpopts.IgnoreFields(v1alpha2.ActionStatus{}, "ID"),
		cmpopts.IgnoreFields(v1alpha2.Action{}, "If"),
		cmpopts.EquateEmpty(),
	}

	for name, hardwareMap := range map[string]map[string]string{
		"every action":           {"device_1": "aa:bb:cc:dd:ee:ff", "site": "lab", "mode": "full"},
		"an action left out":     {"device_1": "aa:bb:cc:dd:ee:ff", "site": "lab", "mode": "quick"},
		"a worker of another ID": {"device_1": "some-other-agent", "site": "", "mode": "full"},
	} {
		t.Run(name, func(t *testing.T) {
			wf := workflowWith(hardwareMap)
			withTemplate := &Reconciler{client: GetFakeClientBuilder().WithObjects(v2(t, replacedHardware()), tpl.DeepCopy()).Build(), nowFunc: TestTime.Now, references: fakeReferences{}}
			want, err := renderCompatOf(t, withTemplate, wf)
			if err != nil {
				t.Fatalf("rendering the Template: %v", err)
			}
			got, err := fromTasks(t, wf, tasks)
			if err != nil {
				t.Fatalf("rendering the Tasks that replaced the Template: %v", err)
			}

			if len(want.Status.Tasks) != 2 {
				t.Fatalf("the Template rendered %d tasks, want 2", len(want.Status.Tasks))
			}
			if d := cmp.Diff(want.Status.Tasks, got.Status.Tasks, ignoreIDs); d != "" {
				t.Errorf("status.tasks (-from the Template +from its Tasks):\n%s", d)
			}
			if d := cmp.Diff(want.Annotations[annotationGlobalTimeout], got.Annotations[annotationGlobalTimeout]); d != "" {
				t.Errorf("global timeout (-from the Template +from its Tasks):\n%s", d)
			}
			if !meta.IsStatusConditionTrue(got.Status.Conditions, v1alpha2.TemplateRenderedSuccess) {
				t.Errorf("conditions = %+v, want the rendering recorded as a success", got.Status.Conditions)
			}
			// The spec of a Workflow does not change: it still is the one a v1alpha1 Workflow converts to.
			if d := cmp.Diff(v2Workflow(t, wf).Spec, got.Spec); d != "" {
				t.Errorf("spec (-as created +after rendering):\n%s", d)
			}
			for _, task := range got.Status.Tasks {
				if task.ID == "" || task.AgentID != hardwareMap["device_1"] {
					t.Errorf("task %q: id %q, agent %q; want an ID and the worker the hardwareMap names", task.Name, task.ID, task.AgentID)
				}
			}
		})
	}

	t.Run("the hardwareMap does not name the worker", func(t *testing.T) {
		got, err := fromTasks(t, workflowWith(map[string]string{"site": "lab", "mode": "full"}), tasks)
		if err == nil || !strings.Contains(err.Error(), `hardwareMap has no such key`) {
			t.Fatalf("err = %v, want the missing worker", err)
		}
		if c := meta.FindStatusCondition(got.Status.Conditions, v1alpha2.TemplateRenderedSuccess); c == nil || c.Status != metav1.ConditionFalse || !strings.Contains(c.Message, "device_1") {
			t.Errorf("render condition = %+v, want it to say which key is missing", c)
		}
	})

	t.Run("a Task of the Template is gone", func(t *testing.T) {
		got, err := fromTasks(t, workflowWith(map[string]string{"device_1": "a", "site": "lab", "mode": "full"}), tasks[:1])
		if err == nil || !strings.Contains(err.Error(), "of which 1 are left") {
			t.Fatalf("err = %v, want it to say that a Task is missing", err)
		}
		if len(got.Status.Tasks) != 0 {
			t.Errorf("status.tasks = %+v, want none: half a Template is not run", got.Status.Tasks)
		}
		if c := meta.FindStatusCondition(got.Status.Conditions, v1alpha2.TemplateRenderedSuccess); c == nil || c.Status != metav1.ConditionFalse {
			t.Errorf("render condition = %+v, want a failure", c)
		}
	})

	t.Run("neither the Template nor Tasks", func(t *testing.T) {
		unrelated := v1alpha2.Task{ObjectMeta: metav1.ObjectMeta{Name: "unrelated", Namespace: "default"}, Spec: v1alpha2.TaskSpec{Actions: []v1alpha2.Action{{Name: "a", Image: "alpine"}}}}
		got, err := fromTasks(t, workflowWith(map[string]string{"device_1": "a"}), []v1alpha2.Task{unrelated})
		if err == nil || !strings.Contains(err.Error(), "no template found") {
			t.Fatalf("err = %v, want the Template not found", err)
		}
		if c := meta.FindStatusCondition(got.Status.Conditions, v1alpha2.TemplateRenderedSuccess); c == nil || c.Message != "template not found" {
			t.Errorf("render condition = %+v, want template not found", c)
		}
	})
}
