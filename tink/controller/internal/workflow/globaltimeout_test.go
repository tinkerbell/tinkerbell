package workflow

import (
	"testing"
	"time"

	v1alpha2 "github.com/tinkerbell/tinkerbell/api/v1alpha2/tinkerbell"
	"github.com/tinkerbell/tinkerbell/tink/internal/engine"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// globalTimeout is the global_timeout of the test Templates.
const globalTimeout = 1800 * time.Second

// startedCompat returns a harness on a Workflow created through v1alpha1 from the Template tpl. The
// Workflow has rendered, and its Agent picked up the first Action at the harness's time.
func startedCompat(t *testing.T, tpl string) *harness {
	t.Helper()
	objs := compatSeed(t, &tpl, "machine1")
	h := newHarness(t, objs[1].(*v1alpha2.Workflow), fakeReferences{}, objs[0], objs[2])
	h.reconcile()
	h.agent(func(wf *v1alpha2.Workflow) { engine.Start(wf, metav1.NewTime(h.now)) })
	return h
}

func wantTimedOut(t *testing.T, wf *v1alpha2.Workflow) {
	t.Helper()
	if c := condition(wf, v1alpha2.WorkflowConditionSucceeded); c == nil || c.Status != metav1.ConditionFalse || c.Reason != v1alpha2.ReasonTimedOut {
		t.Fatalf("Succeeded = %+v, want False/%s", c, v1alpha2.ReasonTimedOut)
	}
}

// The controller first sees the Workflow running only after the Agent has finished the first
// Action and asked for the next one, so the second Action is already the current one. The global
// timeout must still count, and the Workflow must time out once it has passed.
func TestReconcileRunningArmsGlobalTimeoutAfterFirstAction(t *testing.T) {
	h := startedCompat(t, templateWithDiskTemplate)
	h.succeed()
	h.agent(func(wf *v1alpha2.Workflow) { engine.Start(wf, metav1.NewTime(h.now)) })
	if _, a, ok := engine.Current(h.get()); !ok || a != 1 {
		t.Fatalf("current action = %d, %v; want the second one", a, ok)
	}

	if res := h.reconcile(); res.RequeueAfter != globalTimeout {
		t.Fatalf("RequeueAfter = %v, want a requeue at the deadline, %v", res.RequeueAfter, globalTimeout)
	}

	h.now = h.now.Add(globalTimeout + time.Minute)
	h.reconcile()
	wantTimedOut(t, h.get())
}

// While the first Action is still running, when it started is all that is known of it. The
// global timeout counts from the start of the Workflow, so a Workflow whose first Action never
// finishes still times out.
func TestReconcileRunningArmsGlobalTimeoutDuringFirstAction(t *testing.T) {
	h := startedCompat(t, minimalTemplate)

	res := h.reconcile()
	if got := h.get(); got.Status.StartTime == nil || !got.Status.StartTime.Time.Equal(h.now) {
		t.Fatalf("startTime = %v, want %v", got.Status.StartTime, h.now)
	}
	if res.RequeueAfter != globalTimeout {
		t.Fatalf("RequeueAfter = %v, want %v", res.RequeueAfter, globalTimeout)
	}
}

// A running Workflow must be requeued for its deadline on every reconcile: after a controller
// restart, the requeue from an earlier reconcile is gone, and a Workflow waiting for an Agent that
// never checks in gets no other event. At the deadline it has timed out.
func TestReconcileRunningRequeuesForArmedGlobalTimeout(t *testing.T) {
	h := startedCompat(t, minimalTemplate)
	start := h.now

	h.now = start.Add(10 * time.Minute)
	for range 2 {
		if res := h.reconcile(); res.RequeueAfter != 20*time.Minute {
			t.Fatalf("RequeueAfter = %v, want %v", res.RequeueAfter, 20*time.Minute)
		}
	}
	if got := h.get(); !got.Status.StartTime.Time.Equal(start) {
		t.Fatalf("startTime changed to %v", got.Status.StartTime)
	}

	h.now = start.Add(globalTimeout)
	h.reconcile()
	wantTimedOut(t, h.get())
}
