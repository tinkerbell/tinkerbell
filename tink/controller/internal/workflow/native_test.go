package workflow

import (
	"context"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp/cmpopts"
	v1alpha2 "github.com/tinkerbell/tinkerbell/api/v1alpha2/tinkerbell"
	"github.com/tinkerbell/tinkerbell/api/v1alpha2/tinkerbell/bmc"
	"github.com/tinkerbell/tinkerbell/tink/internal/engine"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

// nativeHardware is the Hardware hw1, with an Agent, a netboot-disabled interface and a BMC.
func nativeHardware() *v1alpha2.Hardware {
	return &v1alpha2.Hardware{
		ObjectMeta: metav1.ObjectMeta{Name: "hw1", Namespace: "default"},
		Spec: v1alpha2.HardwareSpec{
			Agent:             &v1alpha2.Agent{ID: "agent-hw"},
			Instance:          &v1alpha2.Instance{UserData: valueToPointer("{{ .references.ud.data.v }}")},
			NetworkInterfaces: v1alpha2.NetworkInterfaces{mac1: {Netboot: &v1alpha2.Netboot{Disabled: valueToPointer(true)}}},
			BMC:               &v1alpha2.HardwareBMC{Connection: bmc.Connection{Host: "10.0.0.1"}},
		},
	}
}

// nativeWorkflow runs task-a on the Hardware hw1 and task-b on agent-2.
func nativeWorkflow() *v1alpha2.Workflow {
	return &v1alpha2.Workflow{
		ObjectMeta: metav1.ObjectMeta{Name: "wf", Namespace: "default", UID: "wf-uid"},
		Spec: v1alpha2.WorkflowSpec{
			References: map[string]v1alpha2.Reference{"cfg": {Name: "cfg", Resource: "configmaps", Version: "v1"}},
			TaskInputs: v1alpha2.TaskInputs{
				Env:     map[string]string{"G": "{{ .references.cfg.data.v }}", "SHARED": "global"},
				Vars:    map[string]string{"k": "v-{{ .hardware.spec.agent.id }}"},
				Volumes: []v1alpha2.Volume{"/g:/g"},
			},
			TimeoutSeconds: valueToPointer(int64(600)),
			Tasks: []v1alpha2.WorkflowTask{
				{
					Name:    "task-a",
					Target:  v1alpha2.WorkflowTaskTarget{HardwareRef: &v1alpha2.SimpleReference{Name: "hw1"}},
					TaskRef: &v1alpha2.SimpleReference{Name: "task-a"},
					TaskInputs: v1alpha2.TaskInputs{
						Env:     map[string]string{"SHARED": "extra"},
						Volumes: []v1alpha2.Volume{"/e:/e"},
					},
				},
				{
					Name:    "task-b",
					Target:  v1alpha2.WorkflowTaskTarget{AgentID: "agent-2"},
					TaskRef: &v1alpha2.SimpleReference{Name: "task-b"},
				},
			},
		},
	}
}

func nativeTasks() []client.Object {
	return []client.Object{
		&v1alpha2.Task{
			ObjectMeta: metav1.ObjectMeta{Name: "task-a", Namespace: "default"},
			Spec: v1alpha2.TaskSpec{
				Env:        map[string]string{"T": "{{ .task.spec.vars.x }}", "SHARED": "task"},
				Vars:       map[string]string{"x": "y"},
				References: map[string]v1alpha2.Reference{"r": {Name: "r", Resource: "secrets", Version: "v1"}},
				Volumes:    []v1alpha2.Volume{"/t:/t"},
				Actions: []v1alpha2.Action{
					{
						Name: "a1", Image: "alpine", Command: "/bin/sh",
						Args: []string{"-c", "echo {{ .task.spec.vars.x }}"},
						Env: map[string]string{
							"UD":  "{{ .hardware.spec.instance.userData }}",
							"WF":  "{{ .workflow.spec.vars.k }}",
							"REF": "{{ .references.r.data.z }}",
						},
						TimeoutSeconds: valueToPointer(int64(60)),
					},
					{Name: "a2", Image: "alpine", If: `{{ eq .hardware.spec.agent.id "nope" }}`},
					{Name: "a3", Image: "alpine", If: "TRUE"},
				},
			},
		},
		&v1alpha2.Task{
			ObjectMeta: metav1.ObjectMeta{Name: "task-b", Namespace: "default"},
			Spec:       v1alpha2.TaskSpec{Actions: []v1alpha2.Action{{Name: "b1", Image: "alpine", If: "false"}}},
		},
	}
}

func nativeReferences() fakeReferences {
	rendered := nativeHardware()
	rendered.Spec.Instance.UserData = valueToPointer("#cloud-config")
	return fakeReferences{
		rendered2: rendered,
		refsFor: map[string]map[string]any{
			"wf":     {"cfg": map[string]any{"data": map[string]any{"v": "gv"}}},
			"task-a": {"r": map[string]any{"data": map[string]any{"z": "zz"}}},
		},
	}
}

// harness is a Reconciler on a fake cluster, and a Workflow in it.
type harness struct {
	t   *testing.T
	r   *Reconciler
	c   client.Client
	key types.NamespacedName
	now time.Time
}

func newHarness(t *testing.T, wf *v1alpha2.Workflow, refs fakeReferences, objs ...client.Object) *harness {
	t.Helper()
	c := GetFakeClientBuilder().WithObjects(append(objs, wf)...).Build()
	h := &harness{t: t, c: c, key: client.ObjectKeyFromObject(wf), now: TestTime.Now()}
	h.r = NewReconciler(c, refs)
	h.r.nowFunc = func() time.Time { return h.now }
	return h
}

func (h *harness) reconcile() reconcile.Result {
	h.t.Helper()
	res, err := h.r.Reconcile(context.Background(), reconcile.Request{NamespacedName: h.key})
	if err != nil {
		h.t.Fatalf("reconcile: %v", err)
	}
	return res
}

func (h *harness) get() *v1alpha2.Workflow {
	h.t.Helper()
	got := &v1alpha2.Workflow{}
	if err := h.c.Get(context.Background(), h.key, got); err != nil {
		h.t.Fatal(err)
	}
	return got
}

// agent acts as the Tink server does for an Agent: f changes the status of the Workflow it reads.
func (h *harness) agent(f func(*v1alpha2.Workflow)) {
	h.t.Helper()
	wf := h.get()
	f(wf)
	if err := h.c.Status().Update(context.Background(), wf); err != nil {
		h.t.Fatal(err)
	}
}

// succeed reports the current action succeeded.
func (h *harness) succeed() {
	h.t.Helper()
	h.agent(func(wf *v1alpha2.Workflow) { engine.Advance(wf, metav1.NewTime(h.now)) })
}

// condition returns the Workflow condition of a type, or nil.
func condition(wf *v1alpha2.Workflow, typ string) *metav1.Condition {
	return apimeta.FindStatusCondition(wf.Status.Conditions, typ)
}

// completeJob makes the Job key, if it exists, complete. The fake client gives objects no UID, which the
// engine tracks Jobs by and the API server sets, so the Job is created again with one.
func completeJob(t *testing.T, c client.Client, key types.NamespacedName) *bmc.Job {
	t.Helper()
	job := &bmc.Job{}
	if err := c.Get(context.Background(), key, job); err != nil {
		return nil
	}
	if job.UID != "" {
		return job
	}
	if err := c.Delete(context.Background(), job); err != nil {
		t.Fatal(err)
	}
	done := &bmc.Job{
		ObjectMeta: metav1.ObjectMeta{Name: job.Name, Namespace: job.Namespace, UID: "job-uid", OwnerReferences: job.OwnerReferences},
		Spec:       job.Spec,
		Status:     bmc.JobStatus{Conditions: []bmc.Condition{{Type: bmc.ConditionTypeCompleted, Status: bmc.ConditionStatusTrue}}},
	}
	if err := c.Create(context.Background(), done); err != nil {
		t.Fatal(err)
	}
	return job
}

// ignoreIDs ignores the IDs a rendering generates.
var ignoreIDs = cmpopts.IgnoreFields(v1alpha2.ActionStatus{}, "ID")
