package translate

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"
	"github.com/tinkerbell/tinkerbell/api/conversion"
	v1alpha1 "github.com/tinkerbell/tinkerbell/api/v1alpha1/tinkerbell"
	v1alpha2 "github.com/tinkerbell/tinkerbell/api/v1alpha2/tinkerbell"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

const ns = "tink"

// twoTasks is a Template that translates: two tasks on the enrolling Agent.
const twoTasks = `version: "0.1"
name: provision
global_timeout: 1800
tasks:
  - name: "os install"
    worker: "{{.device_1}}"
    actions:
      - name: "stream"
        image: quay.io/tinkerbell/actions/image2disk:latest
        timeout: 600
        environment:
          DEST_DISK: "{{ index .Hardware.Disks 0 }}"
          SITE: "{{ .site }}"
  - name: "reboot"
    worker: "{{.device_1}}"
    actions:
      - name: "reboot"
        image: quay.io/tinkerbell/actions/reboot:latest
        timeout: 90
`

// oneTask is twoTasks without its second task.
const oneTask = `version: "0.1"
name: provision
global_timeout: 1800
tasks:
  - name: "os install"
    worker: "{{.device_1}}"
    actions:
      - name: "stream"
        image: quay.io/tinkerbell/actions/image2disk:latest
        timeout: 600
`

// structural cannot translate: a range produces its actions.
const structural = `version: "0.1"
name: provision
global_timeout: 1800
tasks:
  - name: "os install"
    worker: "{{.device_1}}"
    actions:
{{- range .disks }}
      - name: "wipe {{ . }}"
        image: quay.io/tinkerbell/actions/wipe:latest
{{- end }}
`

func newClient(t *testing.T, objs ...client.Object) client.Client {
	t.Helper()
	s := runtime.NewScheme()
	if err := v1alpha1.AddToScheme(s); err != nil {
		t.Fatal(err)
	}
	if err := v1alpha2.AddToScheme(s); err != nil {
		t.Fatal(err)
	}
	return fake.NewClientBuilder().WithScheme(s).WithObjects(objs...).Build()
}

// template returns the Template "provision" with data.
func template(data string) *v1alpha1.Template {
	return &v1alpha1.Template{
		ObjectMeta: metav1.ObjectMeta{Name: "provision", Namespace: ns, UID: types.UID("uid-provision")},
		Spec:       v1alpha1.TemplateSpec{Data: &data},
	}
}

func tasksOf(t *testing.T, c client.Client) map[string]v1alpha2.Task {
	t.Helper()
	list := &v1alpha2.TaskList{}
	if err := c.List(context.Background(), list); err != nil {
		t.Fatal(err)
	}
	out := map[string]v1alpha2.Task{}
	for _, task := range list.Items {
		out[task.Name] = task
	}
	return out
}

func drain(rec *events.FakeRecorder) []string {
	var out []string
	for {
		select {
		case e := <-rec.Events:
			out = append(out, e)
		default:
			return out
		}
	}
}

func reconcileTemplate(t *testing.T, r *TemplateReconciler, name string) {
	t.Helper()
	if _, err := r.Reconcile(context.Background(), reconcile.Request{NamespacedName: types.NamespacedName{Namespace: ns, Name: name}}); err != nil {
		t.Fatal(err)
	}
}

func setData(t *testing.T, c client.Client, name, data string) {
	t.Helper()
	tpl := &v1alpha1.Template{}
	if err := c.Get(context.Background(), types.NamespacedName{Namespace: ns, Name: name}, tpl); err != nil {
		t.Fatal(err)
	}
	tpl.Spec.Data = &data
	if err := c.Update(context.Background(), tpl); err != nil {
		t.Fatal(err)
	}
}

func annotationOf(t *testing.T, c client.Client, obj client.Object) (string, bool) {
	t.Helper()
	if err := c.Get(context.Background(), client.ObjectKeyFromObject(obj), obj); err != nil {
		t.Fatal(err)
	}
	v, ok := obj.GetAnnotations()[AnnotationTranslation]
	return v, ok
}

// templateExists returns whether the Template "provision" is there.
func templateExists(t *testing.T, c client.Client) bool {
	t.Helper()
	err := c.Get(context.Background(), types.NamespacedName{Namespace: ns, Name: "provision"}, &v1alpha1.Template{})
	if err != nil && !apierrors.IsNotFound(err) {
		t.Fatal(err)
	}
	return err == nil
}

// putTemplate makes the Template "provision" hold data: it changes the one that is there, or creates
// one, as the manifest a Template came from does when it is applied again.
func putTemplate(t *testing.T, c client.Client, data string) {
	t.Helper()
	if templateExists(t, c) {
		setData(t, c, "provision", data)
		return
	}
	tpl := template(data)
	tpl.UID = types.UID("uid-" + strings.ReplaceAll(t.Name(), "/", "-") + "-again")
	if err := c.Create(context.Background(), tpl); err != nil {
		t.Fatal(err)
	}
}

func TestTemplateReconciler(t *testing.T) {
	tpl := template(twoTasks)
	c := newClient(t, tpl)
	rec := events.NewFakeRecorder(10)
	r := NewTemplateReconciler(c, rec)

	// A Template that translates gets one Task per template task, which follows it and has no owner.
	reconcileTemplate(t, r, tpl.Name)
	conv, err := ConvertTemplate(tpl)
	if err != nil {
		t.Fatal(err)
	}
	want := conversion.TemplateTasks(tpl, conv)
	got := tasksOf(t, c)
	if len(got) != len(want) {
		t.Fatalf("got Tasks %v, want %d", got, len(want))
	}
	for _, w := range want {
		g, ok := got[w.Name]
		if !ok {
			t.Fatalf("Task %s missing", w.Name)
		}
		if d := cmp.Diff(w.Spec, g.Spec); d != "" {
			t.Errorf("Task %s spec (-want +got):\n%s", w.Name, d)
		}
		if d := cmp.Diff(w.Annotations, g.Annotations); d != "" {
			t.Errorf("Task %s annotations (-want +got):\n%s", w.Name, d)
		}
		if len(g.OwnerReferences) != 0 {
			t.Errorf("Task %s owners = %+v, want none: a Template does not own its Tasks", w.Name, g.OwnerReferences)
		}
	}
	// The Tasks replaced the Template.
	if templateExists(t, c) {
		t.Fatal("the Template still exists, want it deleted once its Tasks are there")
	}
	if e := drain(rec); len(e) != 0 {
		t.Errorf("events = %v, want none", e)
	}
	// What is left of it is in the Tasks: all a Workflow or a rule set that names it needs.
	left, names, err := TemplateFromTasks(context.Background(), c, ns, tpl.Name)
	if err != nil {
		t.Fatal(err)
	}
	if d := cmp.Diff(conv, left); d != "" {
		t.Errorf("the Template as its Tasks hold it (-converted +from the Tasks):\n%s", d)
	}
	if d := cmp.Diff(conversion.TemplateTaskNames(tpl.Name, conv), names); d != "" {
		t.Errorf("the Tasks of the Template, in its order (-want +got):\n%s", d)
	}

	// A Template that is created again without one of its tasks, as the manifest it came from does,
	// deletes the Task of that task, and is deleted again.
	putTemplate(t, c, oneTask)
	reconcileTemplate(t, r, tpl.Name)
	if got := tasksOf(t, c); len(got) != 1 || got["provision-os-install"].Name == "" {
		t.Fatalf("got Tasks %v, want only provision-os-install", got)
	}
	if templateExists(t, c) {
		t.Fatal("the Template that was created again still exists")
	}

	// A Template that does not translate keeps no Tasks, stays, is annotated, and gets one Warning event.
	putTemplate(t, c, structural)
	reconcileTemplate(t, r, tpl.Name)
	reconcileTemplate(t, r, tpl.Name)
	if got := tasksOf(t, c); len(got) != 0 {
		t.Fatalf("got Tasks %v, want none", got)
	}
	if !templateExists(t, c) {
		t.Fatal("a Template that nothing replaced was deleted")
	}
	if reason, ok := annotationOf(t, c, &v1alpha1.Template{ObjectMeta: tpl.ObjectMeta}); !ok || !strings.Contains(reason, "range") {
		t.Errorf("annotation = %q, %v; want the reason", reason, ok)
	}
	if e := drain(rec); len(e) != 1 || !strings.HasPrefix(e[0], "Warning TranslationFailed") {
		t.Errorf("events = %v, want one TranslationFailed warning", e)
	}

	// Once it translates, its Tasks replace it.
	putTemplate(t, c, twoTasks)
	reconcileTemplate(t, r, tpl.Name)
	if got := tasksOf(t, c); len(got) != 2 {
		t.Fatalf("got Tasks %v, want 2", got)
	}
	if templateExists(t, c) {
		t.Error("the Template that translates again still exists")
	}

	// A Template that is gone is not an error, and its Tasks stay.
	before := tasksOf(t, c)
	reconcileTemplate(t, r, tpl.Name)
	reconcileTemplate(t, r, "missing")
	if d := cmp.Diff(before, tasksOf(t, c)); d != "" {
		t.Errorf("the Tasks of a Template that is gone changed (-before +after):\n%s", d)
	}
}

// TestTemplateReconcilerDelete verifies how a replaced Template is deleted: only the object that was
// translated, not one created under its name since, without asking the API server to orphan what it
// owns, and again when the delete failed.
func TestTemplateReconcilerDelete(t *testing.T) {
	tpl := template(oneTask)
	var got []client.DeleteOptions
	fail := true
	c := interceptor.NewClient(newClient(t, tpl).(client.WithWatch), interceptor.Funcs{
		Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
			if _, ok := obj.(*v1alpha1.Template); ok {
				o := client.DeleteOptions{}
				o.ApplyOptions(opts)
				got = append(got, o)
				if fail {
					return apierrors.NewInternalError(context.DeadlineExceeded)
				}
			}
			return c.Delete(ctx, obj, opts...)
		},
	})
	r := NewTemplateReconciler(c, events.NewFakeRecorder(10))
	req := reconcile.Request{NamespacedName: client.ObjectKeyFromObject(tpl)}

	if _, err := r.Reconcile(context.Background(), req); err == nil {
		t.Fatal("err = nil, want the failed delete reported")
	}
	if !templateExists(t, c) || len(tasksOf(t, c)) != 1 {
		t.Fatalf("Template exists = %v, Tasks %v; want the Template beside its Task", templateExists(t, c), tasksOf(t, c))
	}
	fail = false
	if _, err := r.Reconcile(context.Background(), req); err != nil {
		t.Fatal(err)
	}
	if templateExists(t, c) {
		t.Fatal("the Template still exists")
	}
	if len(got) != 2 {
		t.Fatalf("deletes = %d, want 2", len(got))
	}
	for _, o := range got {
		// Not Orphan: an object deleted that way stays, marked as being deleted, where nothing collects garbage.
		if o.PropagationPolicy == nil || *o.PropagationPolicy != metav1.DeletePropagationBackground {
			t.Errorf("propagation policy = %v, want Background", o.PropagationPolicy)
		}
		if o.Preconditions == nil || o.Preconditions.UID == nil || *o.Preconditions.UID != tpl.UID {
			t.Errorf("preconditions = %+v, want the UID of the Template that was translated", o.Preconditions)
		}
	}
}

// A Task follows its Template while it is annotated with it. With the Template gone nothing puts back
// what somebody changes in the Task; a Template that is created again does.
func TestTemplateReconcilerFollowedTask(t *testing.T) {
	tpl := template(oneTask)
	c := newClient(t, tpl)
	r := NewTemplateReconciler(c, events.NewFakeRecorder(10))
	reconcileTemplate(t, r, tpl.Name)
	want := tasksOf(t, c)["provision-os-install"]

	edited := want.DeepCopy()
	edited.Spec.Actions[0].Image = "alpine:edited"
	if err := c.Update(context.Background(), edited); err != nil {
		t.Fatal(err)
	}
	reqs := templateOfTask(context.Background(), edited)
	if d := cmp.Diff([]reconcile.Request{{NamespacedName: types.NamespacedName{Namespace: ns, Name: tpl.Name}}}, reqs); d != "" {
		t.Fatalf("the Template of the Task (-want +got):\n%s", d)
	}
	reconcileTemplate(t, r, tpl.Name)
	if got := tasksOf(t, c)["provision-os-install"].Spec.Actions[0].Image; got != "alpine:edited" {
		t.Errorf("image = %q, want the edit kept: the Template is gone", got)
	}

	putTemplate(t, c, oneTask)
	reconcileTemplate(t, r, tpl.Name)
	if d := cmp.Diff(want.Spec, tasksOf(t, c)["provision-os-install"].Spec); d != "" {
		t.Errorf("a Task that follows a Template that was created again (-want +got):\n%s", d)
	}
	if templateExists(t, c) {
		t.Error("the Template that was created again still exists")
	}
}

// A Task whose annotation was removed is somebody's: it is not changed, whatever its Template becomes.
// A Template that needs the name of that Task for one of its own is not replaced, and says why.
func TestTemplateReconcilerTakenOverTask(t *testing.T) {
	tests := map[string]struct {
		data       string
		replaced   bool
		wantReason string
	}{
		"the same Template": {data: twoTasks, wantReason: `task "provision-reboot" already exists and was not translated from this template`},
		"without the task":  {data: oneTask, replaced: true},
		"not translating":   {data: structural, wantReason: "range"},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			c := newClient(t, template(twoTasks))
			rec := events.NewFakeRecorder(10)
			r := NewTemplateReconciler(c, rec)
			reconcileTemplate(t, r, "provision")

			mine := tasksOf(t, c)["provision-reboot"]
			delete(mine.Annotations, conversion.AnnotationTemplate)
			mine.Spec.Actions[0].Image = "alpine:mine"
			if err := c.Update(context.Background(), &mine); err != nil {
				t.Fatal(err)
			}
			if reqs := templateOfTask(context.Background(), &mine); len(reqs) != 0 {
				t.Errorf("the Template of a Task that follows none = %v", reqs)
			}
			// What is left of the Template is no longer all of it.
			if _, _, err := TemplateFromTasks(context.Background(), c, ns, "provision"); !IsNotTranslated(err) || !strings.Contains(err.Error(), "of which 1 are left") {
				t.Errorf("the Template from its Tasks: err = %v, want it to say that a Task is missing", err)
			}

			putTemplate(t, c, tt.data)
			reconcileTemplate(t, r, "provision")
			reconcileTemplate(t, r, "provision")
			got, ok := tasksOf(t, c)["provision-reboot"]
			if !ok || got.Spec.Actions[0].Image != "alpine:mine" || conversion.TaskTemplate(&got) != "" {
				t.Errorf("the Task that was taken over = %+v, %v; want it as it was left", got, ok)
			}
			if replaced := !templateExists(t, c); replaced != tt.replaced {
				t.Fatalf("the Template was replaced = %v, want %v", replaced, tt.replaced)
			}
			if tt.replaced {
				if e := drain(rec); len(e) != 0 {
					t.Errorf("events = %v, want none", e)
				}
				return
			}
			if reason, _ := annotationOf(t, c, &v1alpha1.Template{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "provision"}}); !strings.Contains(reason, tt.wantReason) {
				t.Errorf("annotation = %q, want it to contain %q", reason, tt.wantReason)
			}
			if e := drain(rec); len(e) != 1 {
				t.Errorf("events = %v, want one for two reconciles", e)
			}
		})
	}
}

// A Task translated when Templates owned their Tasks loses the owner reference: with it, deleting the
// Template would delete the Task.
func TestTemplateReconcilerDropsOwnerReference(t *testing.T) {
	tpl := template(oneTask)
	conv, err := ConvertTemplate(tpl)
	if err != nil {
		t.Fatal(err)
	}
	owned := conversion.TemplateTasks(tpl, conv)[0]
	controller := true
	other := metav1.OwnerReference{APIVersion: "v1", Kind: "ConfigMap", Name: "keeper", UID: "uid-keeper"}
	owned.OwnerReferences = []metav1.OwnerReference{
		{APIVersion: v1alpha1.GroupVersion.String(), Kind: "Template", Name: tpl.Name, UID: tpl.UID, Controller: &controller},
		other,
	}
	c := newClient(t, tpl, &owned)
	reconcileTemplate(t, NewTemplateReconciler(c, events.NewFakeRecorder(10)), tpl.Name)

	if d := cmp.Diff([]metav1.OwnerReference{other}, tasksOf(t, c)[owned.Name].OwnerReferences); d != "" {
		t.Errorf("owners (-want +got):\n%s", d)
	}
}

// A Task of the name of a translation that somebody wrote is left as it is, and keeps the Template
// from being replaced: the Template says why, and is replaced once the Task is out of the way.
func TestTemplateReconcilerForeignTask(t *testing.T) {
	tpl := template(oneTask)
	foreign := &v1alpha2.Task{
		ObjectMeta: metav1.ObjectMeta{Name: "provision-os-install", Namespace: ns},
		Spec:       v1alpha2.TaskSpec{Actions: []v1alpha2.Action{{Name: "mine", Image: "alpine"}}},
	}
	c := newClient(t, tpl, foreign)
	rec := events.NewFakeRecorder(10)
	r := NewTemplateReconciler(c, rec)
	reconcileTemplate(t, r, tpl.Name)
	reconcileTemplate(t, r, tpl.Name)

	got := tasksOf(t, c)["provision-os-install"]
	if d := cmp.Diff(foreign.Spec, got.Spec); d != "" {
		t.Errorf("a Task that does not follow the Template was changed (-want +got):\n%s", d)
	}
	if len(got.Annotations) != 0 {
		t.Errorf("annotations = %v, want none", got.Annotations)
	}
	if !templateExists(t, c) {
		t.Fatal("the Template was deleted although somebody's Task has the name of its translation")
	}
	wantReason := `task "provision-os-install" already exists and was not translated from this template; delete the task, or annotate it ` + conversion.AnnotationTemplate + "=provision"
	if reason, _ := annotationOf(t, c, &v1alpha1.Template{ObjectMeta: tpl.ObjectMeta}); !strings.Contains(reason, wantReason) {
		t.Errorf("annotation = %q, want it to contain %q", reason, wantReason)
	}
	if e := drain(rec); len(e) != 1 || !strings.HasPrefix(e[0], "Warning TranslationFailed") {
		t.Errorf("events = %v, want one TranslationFailed warning for two reconciles", e)
	}

	// Annotated as the reason says, the Task follows the Template, which replaces it and is deleted.
	got.Annotations = map[string]string{conversion.AnnotationTemplate: tpl.Name}
	if err := c.Update(context.Background(), &got); err != nil {
		t.Fatal(err)
	}
	reconcileTemplate(t, r, tpl.Name)
	if templateExists(t, c) {
		t.Error("the Template still exists although its translation is there")
	}
	if image := tasksOf(t, c)["provision-os-install"].Spec.Actions[0].Image; image == "alpine" {
		t.Error("the Task that follows the Template was not replaced by its translation")
	}
}

func ruleSet(name, template, agentValue string) *v1alpha1.WorkflowRuleSet {
	return &v1alpha1.WorkflowRuleSet{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns, UID: types.UID("uid-" + name)},
		Spec: v1alpha1.WorkflowRuleSetSpec{
			Rules: []string{`{"chassis":{"serial":["1234"]}}`},
			Workflow: v1alpha1.WorkflowRuleSetWorkflow{
				AddAttributes: true,
				Template:      v1alpha1.TemplateConfig{Ref: template, AgentValue: agentValue, KVs: map[string]string{"site": "lab"}},
			},
		},
	}
}

// ruleSetExists returns whether the rule set of rs's name is there.
func ruleSetExists(t *testing.T, c client.Client, rs *v1alpha1.WorkflowRuleSet) bool {
	t.Helper()
	err := c.Get(context.Background(), client.ObjectKeyFromObject(rs), &v1alpha1.WorkflowRuleSet{})
	if err != nil && !apierrors.IsNotFound(err) {
		t.Fatal(err)
	}
	return err == nil
}

func TestRuleSetReconciler(t *testing.T) {
	tpl := template(twoTasks)
	rs := ruleSet("enroll", tpl.Name, "device_1")
	c := newClient(t, tpl, rs)
	rec := events.NewFakeRecorder(10)
	r := NewRuleSetReconciler(c, rec)
	run := func() {
		t.Helper()
		if _, err := r.Reconcile(context.Background(), reconcile.Request{NamespacedName: types.NamespacedName{Namespace: ns, Name: rs.Name}}); err != nil {
			t.Fatal(err)
		}
	}
	policyOf := func(rs *v1alpha1.WorkflowRuleSet) v1alpha2.PolicySpec {
		t.Helper()
		conv, err := ConvertTemplate(tpl)
		if err != nil {
			t.Fatal(err)
		}
		want, err := conversion.WorkflowRuleSetToPolicy(rs, conv)
		if err != nil {
			t.Fatal(err)
		}
		return want.Spec
	}

	run()
	policy := &v1alpha2.Policy{}
	if err := c.Get(context.Background(), types.NamespacedName{Namespace: ns, Name: rs.Name}, policy); err != nil {
		t.Fatal(err)
	}
	if d := cmp.Diff(policyOf(rs), policy.Spec); d != "" {
		t.Errorf("Policy spec (-want +got):\n%s", d)
	}
	if len(policy.OwnerReferences) != 0 || policy.Annotations[conversion.AnnotationWorkflowRuleSet] != rs.Name {
		t.Errorf("Policy owners = %+v, annotations = %v; want no owner and the rule set it follows", policy.OwnerReferences, policy.Annotations)
	}
	if d := cmp.Diff([]reconcile.Request{{NamespacedName: client.ObjectKeyFromObject(rs)}}, ruleSetOfPolicy(context.Background(), policy)); d != "" {
		t.Errorf("the rule set of the Policy (-want +got):\n%s", d)
	}
	if got := tasksOf(t, c); len(got) != 2 {
		t.Errorf("Tasks = %v, want the Template's two, which the Policy runs", got)
	}
	// The Policy replaced the rule set.
	if ruleSetExists(t, c, rs) {
		t.Error("the rule set still exists, want it deleted once its Policy is there")
	}

	// With the rule set gone nothing puts back what somebody changes in the Policy.
	edited := policy.DeepCopy()
	edited.Spec.WorkflowAutoCreation.Rules[0].Priority = 7
	if err := c.Update(context.Background(), edited); err != nil {
		t.Fatal(err)
	}
	run()
	kept := &v1alpha2.Policy{}
	if err := c.Get(context.Background(), client.ObjectKeyFromObject(policy), kept); err != nil {
		t.Fatal(err)
	}
	if got := kept.Spec.WorkflowAutoCreation.Rules[0].Priority; got != 7 {
		t.Errorf("priority = %d, want the edit kept", got)
	}

	// A rule set that is created again, as the manifests it came from do, is translated into the
	// Policy that follows it, and deleted again.
	again := ruleSet("enroll", tpl.Name, "device_1")
	again.UID = "uid-again"
	again.Spec.Workflow.AddAttributes = false
	if err := c.Create(context.Background(), again); err != nil {
		t.Fatal(err)
	}
	run()
	followed := &v1alpha2.Policy{}
	if err := c.Get(context.Background(), client.ObjectKeyFromObject(policy), followed); err != nil {
		t.Fatal(err)
	}
	if d := cmp.Diff(policyOf(again), followed.Spec); d != "" {
		t.Errorf("the Policy of a rule set created again (-want +got):\n%s", d)
	}
	if ruleSetExists(t, c, rs) {
		t.Error("the rule set that was created again still exists")
	}

	// A rule set whose Template is gone, replaced by its Tasks, is translated from those Tasks: they
	// hold what the Template said, so the Policy is the one the Template would have given.
	if err := c.Delete(context.Background(), tpl); err != nil {
		t.Fatal(err)
	}
	late := ruleSet("enroll", tpl.Name, "device_1")
	late.UID = "uid-late"
	late.Spec.Workflow.AddAttributes = true
	late.Spec.Workflow.Template.KVs = map[string]string{"site": "late"}
	if err := c.Create(context.Background(), late); err != nil {
		t.Fatal(err)
	}
	run()
	fromTasks := &v1alpha2.Policy{}
	if err := c.Get(context.Background(), client.ObjectKeyFromObject(policy), fromTasks); err != nil {
		t.Fatalf("the Policy of a rule set whose Template was deleted: %v, want it kept", err)
	}
	if d := cmp.Diff(policyOf(late), fromTasks.Spec); d != "" {
		t.Errorf("the Policy of a rule set whose Template was replaced by its Tasks (-from the Template +from the Tasks):\n%s", d)
	}
	if got := tasksOf(t, c); len(got) != 2 {
		t.Errorf("Tasks = %v, want the two of the deleted Template", got)
	}
	if ruleSetExists(t, c, rs) {
		t.Error("the rule set whose Template was deleted still exists, want it replaced by its Policy")
	}

	// Without the Template and without all of its Tasks there is nothing to translate the rule set
	// from. It stays and says why, and the Policy that followed it, which ran the Task that is gone, goes.
	gone := tasksOf(t, c)["provision-reboot"]
	if err := c.Delete(context.Background(), &gone); err != nil {
		t.Fatal(err)
	}
	last := ruleSet("enroll", tpl.Name, "device_1")
	last.UID = "uid-last"
	if err := c.Create(context.Background(), last); err != nil {
		t.Fatal(err)
	}
	run()
	if reason, ok := annotationOf(t, c, &v1alpha1.WorkflowRuleSet{ObjectMeta: last.ObjectMeta}); !ok || !strings.Contains(reason, "of which 1 are left") {
		t.Errorf("annotation = %q, %v; want the rule set kept, saying that a Task of its Template is missing", reason, ok)
	}
	if err := c.Get(context.Background(), client.ObjectKeyFromObject(policy), &v1alpha2.Policy{}); !apierrors.IsNotFound(err) {
		t.Errorf("the Policy of a rule set that cannot be translated: %v, want it deleted", err)
	}
	if e := drain(rec); len(e) != 1 {
		t.Errorf("events = %v, want one", e)
	}
	if e := drain(rec); len(e) != 0 {
		t.Errorf("events = %v, want none", e)
	}
}

// A rule set whose Template is not there, and that no Policy follows, has nothing to be translated from.
func TestRuleSetReconcilerWithoutTemplate(t *testing.T) {
	rs := ruleSet("enroll", "provision", "device_1")
	c := newClient(t, rs)
	rec := events.NewFakeRecorder(10)
	if _, err := NewRuleSetReconciler(c, rec).Reconcile(context.Background(), reconcile.Request{NamespacedName: client.ObjectKeyFromObject(rs)}); err != nil {
		t.Fatal(err)
	}
	if reason, ok := annotationOf(t, c, &v1alpha1.WorkflowRuleSet{ObjectMeta: rs.ObjectMeta}); !ok || !strings.Contains(reason, "not found") {
		t.Errorf("annotation = %q, %v; want template not found", reason, ok)
	}
	if e := drain(rec); len(e) != 1 {
		t.Errorf("events = %v, want one", e)
	}
}

// TestRuleSetReconcilerDelete verifies how a replaced rule set is deleted: after the Workflows that
// name it as their owner were released, which would otherwise be deleted with it and enroll their
// Agents again; only the object that was translated, not one created under its name since; and without
// asking the API server to orphan what it owns, which leaves the rule set in place where nothing
// collects garbage.
func TestRuleSetReconcilerDelete(t *testing.T) {
	tpl := template(oneTask)
	rs := ruleSet("enroll", tpl.Name, "device_1")
	controller := true
	keeper := metav1.OwnerReference{APIVersion: "v1", Kind: "ConfigMap", Name: "keeper", UID: "uid-keeper"}
	created := &v1alpha2.Workflow{ObjectMeta: metav1.ObjectMeta{
		Name: "enrolled", Namespace: ns,
		OwnerReferences: []metav1.OwnerReference{
			{APIVersion: v1alpha1.GroupVersion.String(), Kind: "WorkflowRuleSet", Name: rs.Name, UID: rs.UID, Controller: &controller},
			keeper,
		},
	}}
	// Of a rule set of the same name that is gone: not this one's.
	other := &v1alpha2.Workflow{ObjectMeta: metav1.ObjectMeta{
		Name: "earlier", Namespace: ns,
		OwnerReferences: []metav1.OwnerReference{{APIVersion: v1alpha1.GroupVersion.String(), Kind: "WorkflowRuleSet", Name: rs.Name, UID: "uid-earlier"}},
	}}
	ownersOf := func(c client.Client, wf *v1alpha2.Workflow) []metav1.OwnerReference {
		t.Helper()
		got := &v1alpha2.Workflow{}
		if err := c.Get(context.Background(), client.ObjectKeyFromObject(wf), got); err != nil {
			t.Fatal(err)
		}
		return got.OwnerReferences
	}
	var got []client.DeleteOptions
	var ownersAtDelete [][]metav1.OwnerReference
	failDelete, failRelease := false, true
	var c client.Client
	c = interceptor.NewClient(newClient(t, tpl, rs, created, other).(client.WithWatch), interceptor.Funcs{
		Delete: func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
			if _, ok := obj.(*v1alpha1.WorkflowRuleSet); ok {
				o := client.DeleteOptions{}
				o.ApplyOptions(opts)
				got = append(got, o)
				ownersAtDelete = append(ownersAtDelete, ownersOf(c, created))
				if failDelete {
					return apierrors.NewInternalError(context.DeadlineExceeded)
				}
			}
			return cl.Delete(ctx, obj, opts...)
		},
		Patch: func(ctx context.Context, cl client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
			if _, ok := obj.(*v1alpha2.Workflow); ok && failRelease {
				return apierrors.NewInternalError(context.DeadlineExceeded)
			}
			return cl.Patch(ctx, obj, patch, opts...)
		},
	})
	r := NewRuleSetReconciler(c, events.NewFakeRecorder(10))
	req := reconcile.Request{NamespacedName: client.ObjectKeyFromObject(rs)}

	// A Workflow that could not be released keeps the rule set: deleted now, it would take the Workflow along.
	if _, err := r.Reconcile(context.Background(), req); err == nil {
		t.Fatal("err = nil, want the Workflow that was not released reported")
	}
	if !ruleSetExists(t, c, rs) || len(got) != 0 {
		t.Fatalf("the rule set exists = %v after %d deletes; want it kept, and no delete attempted", ruleSetExists(t, c, rs), len(got))
	}

	// A delete that fails is tried again: the rule set is not left beside its Policy.
	failRelease, failDelete = false, true
	if _, err := r.Reconcile(context.Background(), req); err == nil {
		t.Fatal("err = nil, want the failed delete reported")
	}
	if !ruleSetExists(t, c, rs) {
		t.Fatal("the rule set is gone although its delete failed")
	}
	failDelete = false
	if _, err := r.Reconcile(context.Background(), req); err != nil {
		t.Fatal(err)
	}
	if ruleSetExists(t, c, rs) {
		t.Fatal("the rule set still exists")
	}

	if d := cmp.Diff([]metav1.OwnerReference{keeper}, ownersOf(c, created)); d != "" {
		t.Errorf("owners of the Workflow the rule set created (-want +got):\n%s", d)
	}
	if d := cmp.Diff(other.OwnerReferences, ownersOf(c, other)); d != "" {
		t.Errorf("owners of a Workflow that is not the rule set's (-before +after):\n%s", d)
	}
	if len(got) != 2 {
		t.Fatalf("deletes = %d, want 2", len(got))
	}
	for i, o := range got {
		if o.PropagationPolicy == nil || *o.PropagationPolicy != metav1.DeletePropagationBackground {
			t.Errorf("propagation policy = %v, want Background", o.PropagationPolicy)
		}
		if o.Preconditions == nil || o.Preconditions.UID == nil || *o.Preconditions.UID != rs.UID {
			t.Errorf("preconditions = %+v, want the UID of the rule set that was translated", o.Preconditions)
		}
		if d := cmp.Diff([]metav1.OwnerReference{keeper}, ownersAtDelete[i]); d != "" {
			t.Errorf("owners of the Workflow when the rule set was deleted (-want +got):\n%s", d)
		}
	}
}

// A Policy of the rule set's name follows it by its annotation, or, translated when rule sets owned
// their Policies, by its owner reference, which it then loses; it replaces the rule set. Any other
// Policy is somebody's: it is left as it is, and so is the rule set, which says why.
func TestRuleSetReconcilerExistingPolicy(t *testing.T) {
	tpl := template(twoTasks)
	rs := ruleSet("enroll", tpl.Name, "device_1")
	controller := true
	owner := metav1.OwnerReference{APIVersion: v1alpha1.GroupVersion.String(), Kind: "WorkflowRuleSet", Name: rs.Name, UID: rs.UID, Controller: &controller}
	tests := map[string]struct {
		meta    metav1.ObjectMeta
		follows bool
	}{
		"annotated":           {meta: metav1.ObjectMeta{Annotations: map[string]string{conversion.AnnotationWorkflowRuleSet: rs.Name}}, follows: true},
		"owned":               {meta: metav1.ObjectMeta{OwnerReferences: []metav1.OwnerReference{owner}}, follows: true},
		"somebody's":          {meta: metav1.ObjectMeta{}},
		"of another rule set": {meta: metav1.ObjectMeta{Annotations: map[string]string{conversion.AnnotationWorkflowRuleSet: "other"}}},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			existing := &v1alpha2.Policy{ObjectMeta: tt.meta}
			existing.Name, existing.Namespace = rs.Name, ns
			c := newClient(t, tpl.DeepCopy(), rs.DeepCopy(), existing)
			rec := events.NewFakeRecorder(10)
			r := NewRuleSetReconciler(c, rec)
			for range 2 {
				if _, err := r.Reconcile(context.Background(), reconcile.Request{NamespacedName: client.ObjectKeyFromObject(rs)}); err != nil {
					t.Fatal(err)
				}
			}
			got := &v1alpha2.Policy{}
			if err := c.Get(context.Background(), client.ObjectKeyFromObject(existing), got); err != nil {
				t.Fatal(err)
			}
			if translated := got.Spec.WorkflowAutoCreation != nil; translated != tt.follows {
				t.Errorf("the Policy was translated = %v, want %v", translated, tt.follows)
			}
			if kept := ruleSetExists(t, c, rs); kept == tt.follows {
				t.Errorf("the rule set exists = %v, want %v: only a Policy that follows it replaces it", kept, !tt.follows)
			}
			if tt.follows {
				if len(got.OwnerReferences) != 0 {
					t.Errorf("owners = %+v, want none", got.OwnerReferences)
				}
				if got.Annotations[conversion.AnnotationWorkflowRuleSet] != rs.Name {
					t.Errorf("annotations = %v, want the rule set", got.Annotations)
				}
				if e := drain(rec); len(e) != 0 {
					t.Errorf("events = %v, want none", e)
				}
				return
			}
			if d := cmp.Diff(tt.meta.Annotations, got.Annotations); d != "" {
				t.Errorf("annotations of somebody's Policy (-want +got):\n%s", d)
			}
			if reason, ok := annotationOf(t, c, &v1alpha1.WorkflowRuleSet{ObjectMeta: rs.ObjectMeta}); !ok || !strings.Contains(reason, "already exists and was not translated from this rule set") {
				t.Errorf("annotation = %q, %v; want it to name the Policy in the way", reason, ok)
			}
			if e := drain(rec); len(e) != 1 {
				t.Errorf("events = %v, want one for two reconciles", e)
			}
		})
	}
}

func TestRuleSetReconcilerNotTranslated(t *testing.T) {
	tests := map[string]struct {
		ruleSet    *v1alpha1.WorkflowRuleSet
		template   string
		wantReason string
	}{
		"worker is not the enrolling agent": {
			ruleSet:    ruleSet("enroll", "provision", "other"),
			template:   oneTask,
			wantReason: "not on the enrolling Agent",
		},
		"template does not translate": {
			ruleSet:    ruleSet("enroll", "provision", "device_1"),
			template:   structural,
			wantReason: "range",
		},
		"workflow namespace is another namespace": {
			ruleSet: func() *v1alpha1.WorkflowRuleSet {
				rs := ruleSet("enroll", "provision", "device_1")
				rs.Spec.Workflow.Namespace = "elsewhere"
				return rs
			}(),
			template:   oneTask,
			wantReason: "namespace",
		},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			// A Policy that follows the rule set must go: the rule set has no translation to follow.
			stale := &v1alpha2.Policy{ObjectMeta: metav1.ObjectMeta{
				Name: tt.ruleSet.Name, Namespace: ns,
				Annotations: map[string]string{conversion.AnnotationWorkflowRuleSet: tt.ruleSet.Name},
			}}
			// One that somebody took over stays.
			mine := &v1alpha2.Policy{ObjectMeta: metav1.ObjectMeta{Name: "mine", Namespace: ns}}
			c := newClient(t, template(tt.template), tt.ruleSet, stale, mine)
			r := NewRuleSetReconciler(c, events.NewFakeRecorder(10))
			if _, err := r.Reconcile(context.Background(), reconcile.Request{NamespacedName: client.ObjectKeyFromObject(tt.ruleSet)}); err != nil {
				t.Fatal(err)
			}
			if err := c.Get(context.Background(), client.ObjectKeyFromObject(stale), &v1alpha2.Policy{}); !apierrors.IsNotFound(err) {
				t.Errorf("Policy still exists (%v); want it deleted", err)
			}
			if err := c.Get(context.Background(), client.ObjectKeyFromObject(mine), &v1alpha2.Policy{}); err != nil {
				t.Errorf("a Policy that does not follow the rule set: %v, want it kept", err)
			}
			// The rule set has nothing to replace it, and stays.
			if reason, ok := annotationOf(t, c, &v1alpha1.WorkflowRuleSet{ObjectMeta: tt.ruleSet.ObjectMeta}); !ok || !strings.Contains(reason, tt.wantReason) {
				t.Errorf("annotation = %q, %v; want it to contain %q", reason, ok, tt.wantReason)
			}
		})
	}
}

// TestRuleSetOfPolicy verifies which rule sets a Policy's changes reach: a rule set that a Policy
// of its name keeps from being replaced must be looked at again when that Policy changes or goes.
func TestRuleSetOfPolicy(t *testing.T) {
	req := func(name string) reconcile.Request {
		return reconcile.Request{NamespacedName: types.NamespacedName{Namespace: ns, Name: name}}
	}
	tests := map[string]struct {
		annotations map[string]string
		want        []reconcile.Request
	}{
		"follows the rule set of its name": {annotations: map[string]string{conversion.AnnotationWorkflowRuleSet: "enroll"}, want: []reconcile.Request{req("enroll")}},
		"somebody's":                       {want: []reconcile.Request{req("enroll")}},
		"follows another rule set":         {annotations: map[string]string{conversion.AnnotationWorkflowRuleSet: "other"}, want: []reconcile.Request{req("enroll"), req("other")}},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			policy := &v1alpha2.Policy{ObjectMeta: metav1.ObjectMeta{Name: "enroll", Namespace: ns, Annotations: tt.annotations}}
			if d := cmp.Diff(tt.want, ruleSetOfPolicy(context.Background(), policy)); d != "" {
				t.Errorf("(-want +got):\n%s", d)
			}
		})
	}
	if got := ruleSetOfPolicy(context.Background(), &v1alpha1.Template{}); got != nil {
		t.Errorf("for another kind = %v, want none", got)
	}
}

func TestRuleSetsUsing(t *testing.T) {
	c := newClient(t, ruleSet("a", "provision", "device_1"), ruleSet("b", "other", "device_1"), ruleSet("c", "provision", "device_1"))
	r := NewRuleSetReconciler(c, events.NewFakeRecorder(1))
	got := r.ruleSetsUsing(context.Background(), template(oneTask))
	want := []reconcile.Request{
		{NamespacedName: types.NamespacedName{Namespace: ns, Name: "a"}},
		{NamespacedName: types.NamespacedName{Namespace: ns, Name: "c"}},
	}
	if d := cmp.Diff(want, got); d != "" {
		t.Errorf("(-want +got):\n%s", d)
	}
}

// TestStoredPolicySpec verifies a translated Policy compares equal to itself as the API server stores it,
// whatever the spacing and key order of the rule set's rules, so it is not updated on every reconcile.
func TestStoredPolicySpec(t *testing.T) {
	tpl := template(oneTask)
	rs := ruleSet("enroll", tpl.Name, "device_1")
	rs.Spec.Rules = []string{`{"networkInterfaces": {"mac": [{"wildcard": "52:54:*"}, {"prefix": "aa"}]}, "cpu": {"totalCores": [{"numeric": [">=", 8]}]}}`}
	c := newClient(t, tpl, rs)
	r := NewRuleSetReconciler(c, events.NewFakeRecorder(10))
	req := reconcile.Request{NamespacedName: client.ObjectKeyFromObject(rs)}
	if _, err := r.Reconcile(context.Background(), req); err != nil {
		t.Fatal(err)
	}
	policy := &v1alpha2.Policy{}
	if err := c.Get(context.Background(), req.NamespacedName, policy); err != nil {
		t.Fatal(err)
	}
	stored, err := storedPolicySpec(policy.Spec)
	if err != nil {
		t.Fatal(err)
	}
	if d := cmp.Diff(stored, policy.Spec); d != "" {
		t.Errorf("the created Policy is not in stored form (-stored +created):\n%s", d)
	}
	// The rule set's networkInterfaces.mac is the pattern's networkInterfaces.ports.mac, and the rest is
	// kept as written.
	var got any
	if err := json.Unmarshal(apiextensionsv1.JSON(policy.Spec.WorkflowAutoCreation.Rules[0].AttributesPattern).Raw, &got); err != nil {
		t.Fatal(err)
	}
	want := map[string]any{
		"cpu":               map[string]any{"totalCores": []any{map[string]any{"numeric": []any{">=", float64(8)}}}},
		"networkInterfaces": map[string]any{"ports": map[string]any{"mac": []any{map[string]any{"wildcard": "52:54:*"}, map[string]any{"prefix": "aa"}}}},
	}
	if d := cmp.Diff(want, got); d != "" {
		t.Errorf("pattern (-want +got):\n%s", d)
	}
	rv := policy.ResourceVersion
	if _, err := r.Reconcile(context.Background(), req); err != nil {
		t.Fatal(err)
	}
	if err := c.Get(context.Background(), req.NamespacedName, policy); err != nil {
		t.Fatal(err)
	}
	if policy.ResourceVersion != rv {
		t.Error("an unchanged Policy was updated")
	}
}

// TestEnsureTemplateTasksCreatedMeanwhile verifies a Task created by the other user of a Template's Tasks
// between the cached read and the create is checked rather than reported as an error.
func TestEnsureTemplateTasksCreatedMeanwhile(t *testing.T) {
	tpl := template(oneTask)
	conv, err := ConvertTemplate(tpl)
	if err != nil {
		t.Fatal(err)
	}
	c := newClient(t, tpl)
	// The other translator's Task, which a stale cache does not have yet.
	if _, err := EnsureTemplateTasks(context.Background(), c, tpl, conv); err != nil {
		t.Fatal(err)
	}
	gets := 0
	stale := interceptor.NewClient(c.(client.WithWatch), interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if _, ok := obj.(*v1alpha2.Task); ok {
				if gets++; gets == 1 {
					return apierrors.NewNotFound(v1alpha2.GroupVersion.WithResource("tasks").GroupResource(), key.Name)
				}
			}
			return c.Get(ctx, key, obj, opts...)
		},
	})
	if _, err := EnsureTemplateTasks(context.Background(), stale, tpl, conv); err != nil {
		t.Fatalf("err = %v, want the concurrently created Task accepted", err)
	}
}

// TestInstalledLegacyKinds: a translation runs only for a kind the API server serves.
func TestInstalledLegacyKinds(t *testing.T) {
	gv := v1alpha1.GroupVersion
	mapperOf := func(kinds ...string) meta.RESTMapper {
		m := meta.NewDefaultRESTMapper([]schema.GroupVersion{gv})
		for _, kind := range kinds {
			m.Add(gv.WithKind(kind), meta.RESTScopeNamespace)
		}
		return m
	}
	tests := map[string]struct {
		mapper meta.RESTMapper
		want   LegacyKinds
	}{
		"both":                 {mapper: mapperOf("Template", "WorkflowRuleSet"), want: LegacyKinds{Templates: true, RuleSets: true}},
		"only Templates":       {mapper: mapperOf("Template", "Workflow"), want: LegacyKinds{Templates: true}},
		"only rule sets":       {mapper: mapperOf("WorkflowRuleSet"), want: LegacyKinds{RuleSets: true}},
		"neither":              {mapper: mapperOf("Workflow", "Hardware")},
		"nothing of the group": {mapper: meta.NewDefaultRESTMapper(nil)},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			got, err := InstalledLegacyKinds(tt.mapper)
			if err != nil {
				t.Fatal(err)
			}
			if got != tt.want {
				t.Errorf("got %+v, want %+v", got, tt.want)
			}
		})
	}

	// Not knowing is not the same as not installed: the translations would silently not run.
	if _, err := InstalledLegacyKinds(failingMapper{RESTMapper: mapperOf()}); err == nil {
		t.Error("err = nil for a mapper that cannot tell, want the failure")
	}
}

type failingMapper struct{ meta.RESTMapper }

func (failingMapper) RESTMapping(schema.GroupKind, ...string) (*meta.RESTMapping, error) {
	return nil, context.DeadlineExceeded
}

// TestRuleSetReconcilerWithoutTheTemplateKind: where the Template CRD was removed, a rule set is
// translated from the Tasks that replaced its Template.
func TestRuleSetReconcilerWithoutTheTemplateKind(t *testing.T) {
	tpl := template(twoTasks)
	conv, err := ConvertTemplate(tpl)
	if err != nil {
		t.Fatal(err)
	}
	rs := ruleSet("enroll", tpl.Name, "device_1")
	objs := []client.Object{rs}
	for _, task := range conversion.TemplateTasks(tpl, conv) {
		objs = append(objs, &task)
	}
	c := interceptor.NewClient(newClient(t, objs...).(client.WithWatch), interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if _, ok := obj.(*v1alpha1.Template); ok {
				return &meta.NoKindMatchError{GroupKind: v1alpha1.GroupVersion.WithKind("Template").GroupKind(), SearchedVersions: []string{"v1alpha1"}}
			}
			return c.Get(ctx, key, obj, opts...)
		},
	})
	if _, err := NewRuleSetReconciler(c, events.NewFakeRecorder(10)).Reconcile(context.Background(), reconcile.Request{NamespacedName: client.ObjectKeyFromObject(rs)}); err != nil {
		t.Fatal(err)
	}
	want, err := conversion.WorkflowRuleSetToPolicy(rs, conv)
	if err != nil {
		t.Fatal(err)
	}
	policy := &v1alpha2.Policy{}
	if err := c.Get(context.Background(), client.ObjectKeyFromObject(rs), policy); err != nil {
		t.Fatal(err)
	}
	if d := cmp.Diff(want.Spec, policy.Spec); d != "" {
		t.Errorf("Policy spec (-from the Template +from the Tasks):\n%s", d)
	}
	if ruleSetExists(t, c, rs) {
		t.Error("the rule set still exists")
	}
}
