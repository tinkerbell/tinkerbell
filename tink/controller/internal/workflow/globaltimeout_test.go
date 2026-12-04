package workflow

import (
	"context"
	"testing"
	"time"

	v1alpha1 "github.com/tinkerbell/tinkerbell/api/v1alpha1/tinkerbell"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

const globalTimeoutSeconds = 1800

// runningWorkflow returns a RUNNING Workflow with two Actions in one Task, in the state the
// Agent and tink-server leave it in. The Agent reports RUNNING before it sets ExecutionStart,
// so tink-server stores a zero ExecutionStart, which round-trips through the API server as
// nil: an Action's ExecutionStart is only known once that Action has finished.
func runningWorkflow(firstActionStart *metav1.Time, current *v1alpha1.CurrentState, stop *metav1.Time) *v1alpha1.Workflow {
	return &v1alpha1.Workflow{
		ObjectMeta: metav1.ObjectMeta{Name: "wf", Namespace: "default"},
		Spec:       v1alpha1.WorkflowSpec{TemplateRef: "tpl", HardwareRef: "hw"},
		Status: v1alpha1.WorkflowStatus{
			State:               v1alpha1.WorkflowStateRunning,
			GlobalTimeout:       globalTimeoutSeconds,
			GlobalExecutionStop: stop,
			AgentID:             "agent",
			CurrentState:        current,
			Tasks: []v1alpha1.Task{{
				ID:      "task-1",
				Name:    "task",
				AgentID: "agent",
				Actions: []v1alpha1.Action{
					{ID: "action-1", Name: "first", State: v1alpha1.WorkflowStateSuccess, ExecutionStart: firstActionStart},
					{ID: "action-2", Name: "second", State: v1alpha1.WorkflowStatePending},
				},
			}},
		},
	}
}

func reconcileWorkflowAt(t *testing.T, wf *v1alpha1.Workflow, now func() time.Time) (reconcile.Result, *v1alpha1.Workflow) {
	t.Helper()
	c := GetFakeClientBuilder().WithObjects(wf).WithStatusSubresource(wf).Build()
	r := &Reconciler{client: c, nowFunc: now, references: fakeReferences{}}
	key := types.NamespacedName{Name: wf.Name, Namespace: wf.Namespace}
	res, err := r.Reconcile(context.Background(), reconcile.Request{NamespacedName: key})
	if err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	got := &v1alpha1.Workflow{}
	if err := c.Get(context.Background(), key, got); err != nil {
		t.Fatalf("get Workflow: %v", err)
	}
	return res, got
}

// The controller first sees the Workflow RUNNING only after the Agent has finished the first
// Action and asked for the next one, so CurrentState is already the second Action. The global
// timeout must still be armed, and the Workflow must time out once it has passed.
func TestReconcileRunningArmsGlobalTimeoutAfterFirstAction(t *testing.T) {
	current := &v1alpha1.CurrentState{AgentID: "agent", TaskID: "task-1", ActionID: "action-2", State: v1alpha1.WorkflowStateRunning}
	wf := runningWorkflow(TestTime.MetaV1BeforeSec(5), current, nil)

	res, got := reconcileWorkflowAt(t, wf, TestTime.Now)
	if got.Status.GlobalExecutionStop == nil {
		t.Fatal("GlobalExecutionStop was not set, so the Workflow can never time out")
	}
	if res.RequeueAfter <= 0 {
		t.Fatalf("expected a requeue at the deadline, got %+v", res)
	}

	later := func() time.Time { return TestTime.AfterSec(globalTimeoutSeconds + 60) }
	_, got = reconcileWorkflowAt(t, got, later)
	if got.Status.State != v1alpha1.WorkflowStateTimeout {
		t.Fatalf("state = %s after the global timeout, want %s", got.Status.State, v1alpha1.WorkflowStateTimeout)
	}
}

// While the first Action is still running its ExecutionStart is not known yet. The global
// timeout must be armed anyway, so a Workflow whose first Action never finishes still times out.
func TestReconcileRunningArmsGlobalTimeoutDuringFirstAction(t *testing.T) {
	current := &v1alpha1.CurrentState{AgentID: "agent", TaskID: "task-1", ActionID: "action-1", State: v1alpha1.WorkflowStateRunning}
	wf := runningWorkflow(nil, current, nil)
	wf.Status.Tasks[0].Actions[0].State = v1alpha1.WorkflowStateRunning

	res, got := reconcileWorkflowAt(t, wf, TestTime.Now)
	if got.Status.GlobalExecutionStop == nil {
		t.Fatal("GlobalExecutionStop was not set while the first Action was running")
	}
	if want := TestTime.AfterSec(globalTimeoutSeconds); !got.Status.GlobalExecutionStop.Time.Equal(want) {
		t.Fatalf("GlobalExecutionStop = %v, want %v", got.Status.GlobalExecutionStop.Time, want)
	}
	if want := time.Duration(globalTimeoutSeconds) * time.Second; res.RequeueAfter != want {
		t.Fatalf("RequeueAfter = %v, want %v", res.RequeueAfter, want)
	}
}

// A Workflow whose deadline is already armed must be requeued for that deadline on every
// reconcile: after a controller restart, the requeue from the reconcile that armed it is gone,
// and a Workflow waiting for an Agent that never checks in gets no other event.
func TestReconcileRunningRequeuesForArmedGlobalTimeout(t *testing.T) {
	current := &v1alpha1.CurrentState{AgentID: "agent", TaskID: "task-1", ActionID: "action-2", State: v1alpha1.WorkflowStateRunning}
	wf := runningWorkflow(TestTime.MetaV1BeforeSec(600), current, TestTime.MetaV1AfterSec(1200))

	res, got := reconcileWorkflowAt(t, wf, TestTime.Now)
	if want := 1200 * time.Second; res.RequeueAfter != want {
		t.Fatalf("RequeueAfter = %v, want %v", res.RequeueAfter, want)
	}
	if !got.Status.GlobalExecutionStop.Time.Equal(TestTime.AfterSec(1200)) {
		t.Fatalf("GlobalExecutionStop changed to %v", got.Status.GlobalExecutionStop.Time)
	}
}
