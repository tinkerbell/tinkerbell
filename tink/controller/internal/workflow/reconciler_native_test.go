package workflow

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	v1alpha2 "github.com/tinkerbell/tinkerbell/api/v1alpha2/tinkerbell"
	"github.com/tinkerbell/tinkerbell/api/v1alpha2/tinkerbell/bmc"
	"github.com/tinkerbell/tinkerbell/tink/internal/engine"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

// varsTask is a Task whose action says what the Workflow's vars are for it.
func varsTask() *v1alpha2.Task {
	return &v1alpha2.Task{
		ObjectMeta: metav1.ObjectMeta{Name: "vars", Namespace: "default"},
		Spec: v1alpha2.TaskSpec{Actions: []v1alpha2.Action{{
			Name: "a", Image: "alpine",
			Env: map[string]string{"K": "{{ .workflow.spec.vars.k }}", "ONLY": "{{ .workflow.spec.vars.only }}"},
		}}},
	}
}

// TestTaskVarsOverlay shows .workflow.spec.vars for a task is the Workflow's vars overlaid by the vars of
// that task: a task sees its own, and the others the Workflow's.
func TestTaskVarsOverlay(t *testing.T) {
	wf := nativeWorkflow()
	wf.Spec.Env, wf.Spec.Volumes = nil, nil
	wf.Spec.Vars = map[string]string{"k": "workflow", "only": "workflow"}
	for i := range wf.Spec.Tasks {
		wf.Spec.Tasks[i].TaskRef = &v1alpha2.SimpleReference{Name: "vars"}
		wf.Spec.Tasks[i].Target = v1alpha2.WorkflowTaskTarget{HardwareRef: &v1alpha2.SimpleReference{Name: "hw1"}}
	}
	wf.Spec.Tasks[0].Env, wf.Spec.Tasks[0].Volumes = nil, nil
	wf.Spec.Tasks[0].Vars = map[string]string{"k": "task-a"}
	h := newHarness(t, wf, fakeReferences{}, varsTask(), nativeHardware())
	h.reconcile()

	got := h.get().Status.Tasks
	want := []map[string]string{
		{"K": "task-a", "ONLY": "workflow"},
		{"K": "workflow", "ONLY": "workflow"},
	}
	for i, w := range want {
		if len(got[i].Actions) != 1 {
			t.Fatalf("task %d = %+v, want one action", i, got[i])
		}
		if d := cmp.Diff(w, got[i].Actions[0].Env); d != "" {
			t.Errorf("task %d env (-want +got):\n%s", i, d)
		}
	}
	// The overlay is for rendering: the Workflow's own vars are not changed.
	if d := cmp.Diff(map[string]string{"k": "workflow", "only": "workflow"}, h.get().Spec.Vars); d != "" {
		t.Errorf("spec.vars (-want +got):\n%s", d)
	}
}

// TestRenderFailureRetryable shows a Task or a reference that is not there for now does not fail the
// Workflow: it records why in TemplateRenderedSuccess, leaves its tasks pending, and renders when what it
// needed appears.
func TestRenderFailureRetryable(t *testing.T) {
	t.Run("missing Task", func(t *testing.T) {
		wf := nativeWorkflow()
		wf.Spec.Tasks[1].TaskRef.Name = "late"
		h := newHarness(t, wf, nativeReferences(), append(nativeTasks(), nativeHardware())...)

		res := h.reconcile()
		got := h.get()
		if res.RequeueAfter != renderRetry {
			t.Errorf("RequeueAfter = %v, want %v", res.RequeueAfter, renderRetry)
		}
		c := condition(got, v1alpha2.TemplateRenderedSuccess)
		if c == nil || c.Status != metav1.ConditionFalse || c.Reason != v1alpha2.ReasonRenderFailed || !strings.Contains(c.Message, "late") {
			t.Fatalf("TemplateRenderedSuccess = %+v, want False/%s naming the Task", c, v1alpha2.ReasonRenderFailed)
		}
		if engine.Finished(got) {
			t.Fatalf("a render failure fails nothing: Succeeded = %+v", condition(got, v1alpha2.WorkflowConditionSucceeded))
		}
		for _, tk := range got.Status.Tasks {
			if tk.State != v1alpha2.WorkflowTaskStatePending || len(tk.Actions) != 0 {
				t.Errorf("task %s = %s with %d actions, want it pending and unrendered", tk.Name, tk.State, len(tk.Actions))
			}
		}

		late := &v1alpha2.Task{
			ObjectMeta: metav1.ObjectMeta{Name: "late", Namespace: "default"},
			Spec:       v1alpha2.TaskSpec{Actions: []v1alpha2.Action{{Name: "l", Image: "alpine"}}},
		}
		if err := h.c.Create(context.Background(), late); err != nil {
			t.Fatal(err)
		}
		h.reconcile()
		got = h.get()
		if c := condition(got, v1alpha2.TemplateRenderedSuccess); c == nil || c.Status != metav1.ConditionTrue {
			t.Fatalf("TemplateRenderedSuccess = %+v, want True once the Task exists", c)
		}
		if len(got.Status.Tasks[1].Actions) != 1 || got.Status.Tasks[0].State != v1alpha2.WorkflowTaskStateWaitingForAgent {
			t.Errorf("tasks = %+v, want both rendered, the first released", got.Status.Tasks)
		}
	})

	t.Run("reference error", func(t *testing.T) {
		wf := nativeWorkflow()
		h := newHarness(t, wf, fakeReferences{err: errors.New("reference denied")}, append(nativeTasks(), nativeHardware())...)
		res := h.reconcile()
		c := condition(h.get(), v1alpha2.TemplateRenderedSuccess)
		if res.RequeueAfter != renderRetry || c == nil || c.Status != metav1.ConditionFalse || !strings.Contains(c.Message, "reference denied") {
			t.Fatalf("result %+v, TemplateRenderedSuccess = %+v; want a retry that names the reference error", res, c)
		}
		if engine.Finished(h.get()) {
			t.Fatal("a reference error fails nothing")
		}
		h.r.references = nativeReferences()
		h.reconcile()
		if c := condition(h.get(), v1alpha2.TemplateRenderedSuccess); c == nil || c.Status != metav1.ConditionTrue {
			t.Fatalf("TemplateRenderedSuccess = %+v, want True once the reference resolves", c)
		}
	})
}

// TestOnCheckInRendersAtCheckIn shows a task with renderPolicy OnCheckIn renders when its Agent checks in,
// not before: the Tink server records the check in with engine.CheckIn, and the controller renders.
func TestOnCheckInRendersAtCheckIn(t *testing.T) {
	wf := nativeWorkflow()
	wf.Spec.Tasks[1].RenderPolicy = v1alpha2.RenderPolicyOnCheckIn
	// The second task exists only once its Agent checks in.
	h := newHarness(t, wf, nativeReferences(), nativeTasks()[0], nativeHardware())
	h.reconcile()
	got := h.get()
	if c := condition(got, v1alpha2.TemplateRenderedSuccess); c == nil || c.Status != metav1.ConditionTrue {
		t.Fatalf("TemplateRenderedSuccess = %+v, want True: the other task renders when created", c)
	}
	if len(got.Status.Tasks[0].Actions) == 0 || len(got.Status.Tasks[1].Actions) != 0 || got.Status.Tasks[1].State != v1alpha2.WorkflowTaskStatePending {
		t.Fatalf("tasks = %+v, want the first rendered and the OnCheckIn task not", got.Status.Tasks)
	}

	// The first task runs to its end.
	h.agent(func(wf *v1alpha2.Workflow) { engine.Start(wf, metav1.NewTime(h.now)) })
	h.succeed()
	h.succeed()
	h.reconcile()
	if got := h.get().Status.Tasks[1]; got.State != v1alpha2.WorkflowTaskStateWaitingForAgent || len(got.Actions) != 0 {
		t.Fatalf("second task = %s with %d actions, want it waiting for its Agent, unrendered", got.State, len(got.Actions))
	}

	// Its Agent has not checked in, so rendering does not happen however many times the controller looks.
	h.reconcile()
	if len(h.get().Status.Tasks[1].Actions) != 0 {
		t.Fatal("rendered before the Agent checked in")
	}

	// The task renders now, with the Task as it is then.
	late := nativeTasks()[1].(*v1alpha2.Task)
	if err := h.c.Create(context.Background(), late); err != nil {
		t.Fatal(err)
	}
	late = &v1alpha2.Task{}
	if err := h.c.Get(context.Background(), client.ObjectKey{Name: "task-b", Namespace: "default"}, late); err != nil {
		t.Fatal(err)
	}
	late.Spec.Actions = []v1alpha2.Action{{Name: "at-check-in", Image: "alpine"}}
	if err := h.c.Update(context.Background(), late); err != nil {
		t.Fatal(err)
	}
	h.agent(func(wf *v1alpha2.Workflow) {
		if !engine.CheckIn(wf, metav1.NewTime(h.now)) {
			t.Error("CheckIn did not accept the Agent")
		}
	})
	h.reconcile()
	got2 := h.get().Status.Tasks[1]
	if len(got2.Actions) != 1 || got2.Actions[0].Name != "at-check-in" || got2.State != v1alpha2.WorkflowTaskStateRunning {
		t.Fatalf("second task = %s %+v, want it running with the action rendered at check in", got2.State, got2.Actions)
	}
}

// TestDisabledAnnotationHoldsStart shows the tinkerbell.org/disabled annotation holds a Workflow that has
// not started, with a Disabled condition, and that removing it releases the Workflow; a Workflow that
// started is not held.
func TestDisabledAnnotationHoldsStart(t *testing.T) {
	wf := nativeWorkflow()
	wf.Annotations = map[string]string{engine.AnnotationDisabled: "maintenance window"}
	h := newHarness(t, wf, nativeReferences(), append(nativeTasks(), nativeHardware())...)
	h.reconcile()
	got := h.get()
	c := condition(got, v1alpha2.WorkflowConditionDisabled)
	if c == nil || c.Status != metav1.ConditionTrue || c.Reason != v1alpha2.ReasonDisabled || c.Message != "maintenance window" {
		t.Fatalf("Disabled = %+v, want True/%s with the annotation's value", c, v1alpha2.ReasonDisabled)
	}
	if engine.Started(got) || got.Status.Tasks[0].State != v1alpha2.WorkflowTaskStatePending || len(got.Status.Tasks[0].Actions) != 0 {
		t.Fatalf("a disabled Workflow starts nothing and renders nothing: %+v", got.Status.Tasks[0])
	}
	if s := condition(got, v1alpha2.WorkflowConditionSucceeded); s == nil || s.Status != metav1.ConditionUnknown || s.Reason != v1alpha2.ReasonPending {
		t.Fatalf("Succeeded = %+v, want Unknown/%s", s, v1alpha2.ReasonPending)
	}
	// Still held on the next look.
	h.reconcile()
	if got := h.get(); got.Status.Tasks[0].State != v1alpha2.WorkflowTaskStatePending {
		t.Fatal("released while still disabled")
	}

	// Removing the annotation releases it.
	stored := h.get()
	delete(stored.Annotations, engine.AnnotationDisabled)
	if err := h.c.Update(context.Background(), stored); err != nil {
		t.Fatal(err)
	}
	h.reconcile()
	got = h.get()
	if c := condition(got, v1alpha2.WorkflowConditionDisabled); c == nil || c.Status != metav1.ConditionFalse {
		t.Errorf("Disabled = %+v, want False once released", c)
	}
	if got.Status.Tasks[0].State != v1alpha2.WorkflowTaskStateWaitingForAgent || len(got.Status.Tasks[0].Actions) == 0 {
		t.Errorf("task = %+v, want it rendered and waiting for its Agent", got.Status.Tasks[0])
	}

	// A Workflow that started goes on when the annotation is added: it holds its Hardware.
	h.agent(func(wf *v1alpha2.Workflow) { engine.Start(wf, metav1.NewTime(h.now)) })
	stored = h.get()
	stored.Annotations = map[string]string{engine.AnnotationDisabled: "too late"}
	if err := h.c.Update(context.Background(), stored); err != nil {
		t.Fatal(err)
	}
	h.reconcile()
	if c := condition(h.get(), v1alpha2.WorkflowConditionDisabled); c != nil && c.Status == metav1.ConditionTrue {
		t.Errorf("Disabled = %+v, a started Workflow is not held", c)
	}
}

// TestBootFailureFailsTheTask shows a boot Job that fails fails the task, with the reason BootFailed,
// and the Workflow with it.
func TestBootFailureFailsTheTask(t *testing.T) {
	wf := nativeWorkflow()
	wf.Spec.Tasks[0].Boot = &v1alpha2.Boot{Method: v1alpha2.BootMethodNetboot}
	h := newHarness(t, wf, nativeReferences(), append(nativeTasks(), nativeHardware())...)
	key := client.ObjectKey{Name: "netboot-wf", Namespace: "default"}
	var reconcileErr error
	for i := 0; i < 6; i++ {
		if _, err := h.r.Reconcile(context.Background(), reconcile.Request{NamespacedName: h.key}); err != nil {
			reconcileErr = err
		}
		job := completeJob(t, h.c, key)
		if job == nil || job.UID == "" {
			continue
		}
		// The Job the controller tracks now fails instead.
		failed := &bmc.Job{}
		if err := h.c.Get(context.Background(), key, failed); err != nil {
			t.Fatal(err)
		}
		failed.Status.Conditions = []bmc.Condition{{Type: bmc.ConditionTypeFailed, Status: bmc.ConditionStatusTrue}}
		if err := h.c.Status().Update(context.Background(), failed); err != nil {
			t.Fatal(err)
		}
	}
	if reconcileErr == nil || !strings.Contains(reconcileErr.Error(), "job failed") {
		t.Errorf("reconcile error = %v, want the Job's failure reported", reconcileErr)
	}
	got := h.get()
	tk := got.Status.Tasks[0]
	if tk.State != v1alpha2.WorkflowTaskStateFailed || tk.Reason != v1alpha2.ReasonBootFailed {
		t.Errorf("task = %s/%s %q, want failed/%s", tk.State, tk.Reason, tk.Message, v1alpha2.ReasonBootFailed)
	}
	if c := condition(got, v1alpha2.WorkflowConditionSucceeded); c == nil || c.Status != metav1.ConditionFalse || c.Reason != v1alpha2.ReasonBootFailed {
		t.Errorf("Succeeded = %+v, want False/%s", c, v1alpha2.ReasonBootFailed)
	}
}

// TestMigratedRunningWorkflowAdvances starts from a v1alpha1-era running Workflow as the migration writes it
// (workflow-running-two-tasks.json), reconciles it, and reports its current action succeeded: it moves on
// to the next action without running finished tasks again, and without creating the boot Jobs it has.
func TestMigratedRunningWorkflowAdvances(t *testing.T) {
	raw, err := os.ReadFile("testdata/workflow-running-two-tasks.json")
	if err != nil {
		t.Fatal(err)
	}
	wf := &v1alpha2.Workflow{}
	if err := json.Unmarshal(raw, wf); err != nil {
		t.Fatal(err)
	}
	wf.ResourceVersion = ""
	before := wf.Status.DeepCopy()
	hw := nativeHardware()
	hw.Name, hw.Namespace = "node-1", wf.Namespace
	hw.Spec.Agent = &v1alpha2.Agent{ID: "00:11:22:33:44:55"}
	c := GetFakeClientBuilder().WithObjects(wf, hw).Build()
	h := &harness{t: t, c: c, key: client.ObjectKeyFromObject(wf), now: wf.Status.StartTime.Add(10 * time.Minute)}
	h.r = NewReconciler(c, fakeReferences{})
	h.r.nowFunc = func() time.Time { return h.now }
	noJobs := func(when string) {
		t.Helper()
		jobs := &bmc.JobList{}
		if err := c.List(context.Background(), jobs); err != nil {
			t.Fatal(err)
		}
		if len(jobs.Items) != 0 {
			t.Fatalf("%s: Jobs created: %d", when, len(jobs.Items))
		}
	}

	// Where it stands: task 1 is running its second action.
	if j, a, ok := engine.Current(wf); !ok || j != 1 || a != 1 {
		t.Fatalf("Current = %d, %d, %v; want task 1, action 1", j, a, ok)
	}

	// Reconciling a Workflow in the middle of a task changes nothing about the work: no Job is created
	// (the boot Jobs it has are not run again), the finished task is not touched.
	h.reconcile()
	noJobs("reconcile")
	got := h.get()
	if d := cmp.Diff(before.Tasks, got.Status.Tasks); d != "" {
		t.Errorf("tasks changed by a reconcile (-before +after):\n%s", d)
	}

	// Its Agent reports reboot succeeded.
	h.succeed()
	if j, a, ok := engine.Current(h.get()); !ok || j != 1 || a != 2 {
		t.Fatalf("Current = %d, %d, %v after reboot; want task 1, action 2 (verify)", j, a, ok)
	}
	h.reconcile()
	noJobs("after reboot")
	if got := h.get(); got.Status.Tasks[0].State != v1alpha2.WorkflowTaskStateSucceeded || got.Status.Tasks[1].Actions[1].State != v1alpha2.ActionStateSucceeded || engine.Finished(got) {
		t.Fatalf("tasks = %+v, want reboot done and the Workflow still running", got.Status.Tasks)
	}

	// And verify: the Workflow is done.
	h.succeed()
	h.reconcile()
	noJobs("after verify")
	got = h.get()
	if !engine.Succeeded(got) || got.Status.Tasks[1].State != v1alpha2.WorkflowTaskStateSucceeded {
		t.Fatalf("Succeeded = %+v, task %s; want the Workflow succeeded", condition(got, v1alpha2.WorkflowConditionSucceeded), got.Status.Tasks[1].State)
	}
	if d := cmp.Diff(before.Tasks[0], got.Status.Tasks[0]); d != "" {
		t.Errorf("the finished task changed (-before +after):\n%s", d)
	}
}

// disableHardware sets spec.workflows.disabled of hw.
func disableHardware(hw *v1alpha2.Hardware, disabled bool) *v1alpha2.Hardware {
	hw.Spec.Workflows = &v1alpha2.HardwareWorkflows{Disabled: &disabled}
	return hw
}

// TestDisabledHardwareHoldsStart shows a Workflow that has not started is held, as the annotation holds it,
// while a Hardware its tasks target has spec.workflows.disabled, boot operations included, and starts once
// the flag is cleared. A Workflow that started is not interrupted.
func TestDisabledHardwareHoldsStart(t *testing.T) {
	wf := nativeWorkflow()
	wf.Spec.Tasks[0].Boot = &v1alpha2.Boot{Method: v1alpha2.BootMethodNetboot}
	h := newHarness(t, wf, nativeReferences(), append(nativeTasks(), disableHardware(nativeHardware(), true))...)
	h.reconcile()
	got := h.get()
	c := condition(got, v1alpha2.WorkflowConditionDisabled)
	if c == nil || c.Status != metav1.ConditionTrue || c.Reason != v1alpha2.ReasonDisabled || !strings.Contains(c.Message, "Hardware hw1 has spec.workflows.disabled") {
		t.Fatalf("Disabled = %+v, want True/%s naming Hardware hw1", c, v1alpha2.ReasonDisabled)
	}
	if engine.Started(got) || got.Status.Tasks[0].State != v1alpha2.WorkflowTaskStatePending || len(got.Status.Tasks[0].Actions) != 0 {
		t.Fatalf("a held Workflow starts nothing and renders nothing: %+v", got.Status.Tasks[0])
	}
	jobs := &bmc.JobList{}
	if err := h.c.List(context.Background(), jobs); err != nil || len(jobs.Items) != 0 {
		t.Fatalf("boot Jobs = %d (%v), want none while the Hardware is disabled", len(jobs.Items), err)
	}

	// The annotation's reason wins when both apply.
	stored := h.get()
	stored.Annotations = map[string]string{engine.AnnotationDisabled: "maintenance window"}
	if err := h.c.Update(context.Background(), stored); err != nil {
		t.Fatal(err)
	}
	h.reconcile()
	if c := condition(h.get(), v1alpha2.WorkflowConditionDisabled); c == nil || c.Message != "maintenance window" {
		t.Fatalf("Disabled = %+v, want the annotation's reason", c)
	}
	stored = h.get()
	delete(stored.Annotations, engine.AnnotationDisabled)
	if err := h.c.Update(context.Background(), stored); err != nil {
		t.Fatal(err)
	}

	// Clearing the flag releases the Workflow.
	hw := &v1alpha2.Hardware{}
	if err := h.c.Get(context.Background(), client.ObjectKey{Namespace: "default", Name: "hw1"}, hw); err != nil {
		t.Fatal(err)
	}
	disableHardware(hw, false)
	if err := h.c.Update(context.Background(), hw); err != nil {
		t.Fatal(err)
	}
	h.reconcile()
	got = h.get()
	c = condition(got, v1alpha2.WorkflowConditionDisabled)
	if c == nil || c.Status != metav1.ConditionFalse || strings.Contains(c.Message, "annotation was removed") {
		t.Errorf("Disabled = %+v, want False with a message that fits both causes", c)
	}
	if got.Status.Tasks[0].State == v1alpha2.WorkflowTaskStatePending {
		t.Errorf("task = %+v, want the Workflow started once the flag is cleared", got.Status.Tasks[0])
	}

	// A Workflow that started is not interrupted when the flag is set.
	h.agent(func(wf *v1alpha2.Workflow) { engine.Start(wf, metav1.NewTime(h.now)) })
	if err := h.c.Get(context.Background(), client.ObjectKey{Namespace: "default", Name: "hw1"}, hw); err != nil {
		t.Fatal(err)
	}
	disableHardware(hw, true)
	if err := h.c.Update(context.Background(), hw); err != nil {
		t.Fatal(err)
	}
	h.reconcile()
	if c := condition(h.get(), v1alpha2.WorkflowConditionDisabled); c != nil && c.Status == metav1.ConditionTrue {
		t.Errorf("Disabled = %+v, a started Workflow is not held", c)
	}
}

// TestMissingHardwareDoesNotHold shows a Hardware that does not exist is not disabled.
func TestMissingHardwareDoesNotHold(t *testing.T) {
	h := newHarness(t, nativeWorkflow(), nativeReferences(), nativeTasks()...)
	h.reconcile()
	if c := condition(h.get(), v1alpha2.WorkflowConditionDisabled); c != nil && c.Status == metav1.ConditionTrue {
		t.Errorf("Disabled = %+v, a missing Hardware does not hold", c)
	}
}

// TestHardwareWorkflows shows a Hardware maps to the Workflows that have not started and reference it.
func TestHardwareWorkflows(t *testing.T) {
	waiting := nativeWorkflow()
	started := nativeWorkflow()
	started.Name, started.UID = "started", "started-uid"
	start := metav1.NewTime(TestTime.Now())
	started.Status.StartTime = &start
	other := nativeWorkflow()
	other.Name, other.UID = "other", "other-uid"
	other.Spec.Tasks[0].Target.HardwareRef.Name = "hw2"
	h := newHarness(t, waiting, nativeReferences(), started, other)

	got := h.r.hardwareWorkflowsOf(context.Background(), nativeHardware())
	if len(got) != 1 || got[0].Name != "wf" || got[0].Namespace != "default" {
		t.Errorf("requests = %v, want only default/wf", got)
	}
	if got := h.r.hardwareWorkflowsOf(context.Background(), &v1alpha2.Workflow{}); len(got) != 0 {
		t.Errorf("requests for a non-Hardware = %v, want none", got)
	}
}
