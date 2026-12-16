package grpc

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"slices"
	"sort"
	"testing"
	"time"

	"github.com/go-logr/logr"
	v1alpha2 "github.com/tinkerbell/tinkerbell/api/v1alpha2/tinkerbell"
	"github.com/tinkerbell/tinkerbell/pkg/backend/kube"
	"github.com/tinkerbell/tinkerbell/pkg/data"
	"github.com/tinkerbell/tinkerbell/pkg/proto"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
)

// The tests in this file describe Workflows as v1alpha2 types, as the Tink controller leaves
// them, and read back what the server writes.

var testNow = time.Date(2026, 12, 8, 10, 0, 0, 0, time.UTC)

// fakeBackend serves Workflows and Hardware from memory, with the indexes of pkg/backend/kube.
type fakeBackend struct {
	// writeErr is what UpdateWorkflow returns, without storing the Workflow.
	writeErr  error
	workflows map[types.NamespacedName]*v1alpha2.Workflow
	hardware  *v1alpha2.Hardware

	reads, lists, writes int
	listed               []data.WorkflowFilter
	appliedInBand        *v1alpha2.Attributes
}

func newFakeBackend(wfs ...*v1alpha2.Workflow) *fakeBackend {
	b := &fakeBackend{workflows: map[types.NamespacedName]*v1alpha2.Workflow{}}
	for _, wf := range wfs {
		b.workflows[types.NamespacedName{Namespace: wf.Namespace, Name: wf.Name}] = wf.DeepCopy()
	}
	return b
}

func (b *fakeBackend) workflow(namespace, name string) *v1alpha2.Workflow {
	return b.workflows[types.NamespacedName{Namespace: namespace, Name: name}]
}

func (b *fakeBackend) ReadWorkflow(_ context.Context, name, namespace string) (*v1alpha2.Workflow, error) {
	b.reads++
	wf := b.workflow(namespace, name)
	if wf == nil {
		return nil, apierrors.NewNotFound(schema.GroupResource{Group: "tinkerbell.org", Resource: "workflows"}, name)
	}
	return wf.DeepCopy(), nil
}

func (b *fakeBackend) ListWorkflows(_ context.Context, f data.WorkflowFilter) ([]v1alpha2.Workflow, error) {
	b.lists++
	b.listed = append(b.listed, f)
	var out []v1alpha2.Workflow
	for _, wf := range b.workflows {
		if f.ByAgentID != "" && !slices.Contains(kube.WorkflowAgentID(wf), f.ByAgentID) {
			continue
		}
		out = append(out, *wf.DeepCopy())
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

func (b *fakeBackend) UpdateWorkflow(_ context.Context, wf *v1alpha2.Workflow, _ data.UpdateOptions) error {
	b.writes++
	if b.writeErr != nil {
		return b.writeErr
	}
	b.workflows[types.NamespacedName{Namespace: wf.Namespace, Name: wf.Name}] = wf.DeepCopy()
	return nil
}

func (b *fakeBackend) ReadHardware(_ context.Context, name, namespace string) (*v1alpha2.Hardware, error) {
	if b.hardware != nil && b.hardware.Name == name && b.hardware.Namespace == namespace {
		return b.hardware.DeepCopy(), nil
	}
	return nil, notFoundError{}
}

func (b *fakeBackend) FilterHardware(_ context.Context, f data.HardwareFilter) (*v1alpha2.Hardware, error) {
	if b.hardware != nil && b.hardware.Spec.Agent != nil && (f.ByAgentID == "" || b.hardware.Spec.Agent.ID == f.ByAgentID) {
		return b.hardware.DeepCopy(), nil
	}
	return nil, notFoundError{}
}

func (b *fakeBackend) UpdateHardware(context.Context, *v1alpha2.Hardware, data.UpdateOptions) error {
	return nil
}

func (b *fakeBackend) ApplyHardwareInBandAttributes(_ context.Context, _, _ string, attrs *v1alpha2.Attributes) error {
	b.appliedInBand = attrs
	return nil
}

func testHandler(b Backend) *Handler {
	return &Handler{Logger: logr.Discard(), Backend: b, NowFunc: func() time.Time { return testNow }}
}

// actionReport is an Agent's report that an Action of the task 01JTASKULIDTASK00000000000 of the Workflow
// tinkerbell/node-1-install succeeded.
func actionReport(agent, action string) *proto.ActionStatusRequest {
	return &proto.ActionStatusRequest{
		WorkflowId:        toPtr("tinkerbell/node-1-install"),
		AgentId:           toPtr(agent),
		TaskId:            toPtr("01JTASKULIDTASK00000000000"),
		ActionId:          toPtr(action),
		ActionName:        toPtr("stream"),
		ActionState:       toPtr(proto.ActionStatusRequest_SUCCESS),
		ExecutionStart:    timestamppb.New(testNow.Add(-30 * time.Second)),
		ExecutionStop:     timestamppb.New(testNow),
		ExecutionDuration: toPtr("30s"),
		Message:           &proto.ActionMessage{Message: toPtr("done")},
	}
}

func readFixture(t *testing.T, name string) *v1alpha2.Workflow {
	t.Helper()
	raw, err := os.ReadFile("testdata/" + name)
	if err != nil {
		t.Fatal(err)
	}
	wf := &v1alpha2.Workflow{}
	if err := json.Unmarshal(raw, wf); err != nil {
		t.Fatal(err)
	}
	return wf
}

func succeeded(wf *v1alpha2.Workflow) metav1.ConditionStatus {
	c := apimeta.FindStatusCondition(wf.Status.Conditions, v1alpha2.WorkflowConditionSucceeded)
	if c == nil {
		return ""
	}
	return c.Status
}

// TestReportByULIDsAfterMigration runs a running Workflow, as an earlier release stored it, through the
// ReportActionStatus handler: the Agent's next report carries the task and action ULIDs it was given before
// the upgrade, and it must update the action and advance the Workflow.
func TestReportByULIDsAfterMigration(t *testing.T) {
	const (
		agent  = "00:11:22:33:44:55"
		action = "01JTASKULIDACTION000000000"
	)
	b := newFakeBackend(readFixture(t, "workflow-running.json"))
	h := testHandler(b)

	if _, err := h.ReportActionStatus(context.Background(), actionReport(agent, action)); err != nil {
		t.Fatalf("ReportActionStatus: %v", err)
	}
	wf := b.workflow("tinkerbell", "node-1-install")
	task := wf.Status.Tasks[0]
	if got := task.Actions[0]; got.State != v1alpha2.ActionStateSucceeded || got.EndTime == nil || got.Message != "done" {
		t.Errorf("action = %+v, want Succeeded with an end time and the Agent's message", got)
	}
	// The task netboots while it runs, so netboot is disallowed after it: the Workflow moves on to its
	// boot operations, which the Tink controller runs.
	if task.State != v1alpha2.WorkflowTaskStateFinishing {
		t.Errorf("task state = %s, want Finishing", task.State)
	}
	if got := succeeded(wf); got != metav1.ConditionUnknown {
		t.Errorf("Succeeded = %q, want Unknown while the task finishes", got)
	}

	// The Agent retries a report whose answer it lost: it is accepted, and changes nothing.
	before := wf.DeepCopy()
	if _, err := h.ReportActionStatus(context.Background(), actionReport(agent, action)); err != nil {
		t.Fatalf("retried ReportActionStatus: %v", err)
	}
	if after := b.workflow("tinkerbell", "node-1-install"); !apiequal(before.Status, after.Status) {
		t.Errorf("a retried report changed the status:\nbefore %+v\nafter  %+v", before.Status, after.Status)
	}

	// An unknown ULID is not the Agent's Action.
	_, err := h.ReportActionStatus(context.Background(), actionReport(agent, "01JNOSUCHACTION00000000000"))
	if status.Code(err) != codes.NotFound {
		t.Errorf("unknown action: err = %v, want NotFound", err)
	}
	// Another Agent's report is not either.
	_, err = h.ReportActionStatus(context.Background(), actionReport("aa:aa:aa:aa:aa:aa", action))
	if status.Code(err) != codes.NotFound {
		t.Errorf("another Agent: err = %v, want NotFound", err)
	}
}

func apiequal(a, b v1alpha2.WorkflowStatus) bool {
	x, _ := json.Marshal(a)
	y, _ := json.Marshal(b)
	return string(x) == string(y)
}

// workflowOf is a Workflow of one task per name, as the Tink controller leaves it once the Hardware
// is booted: every task is Pending but the first, which waits for its Agent.
func workflowOf(name string, tasks ...v1alpha2.WorkflowTask) *v1alpha2.Workflow {
	wf := &v1alpha2.Workflow{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default", UID: types.UID("uid-" + name), CreationTimestamp: metav1.NewTime(testNow.Add(-time.Hour))},
		Spec:       v1alpha2.WorkflowSpec{Tasks: tasks},
	}
	for i, t := range tasks {
		st := v1alpha2.WorkflowTaskStatus{Name: t.Name, ID: types.UID("task-" + t.Name), State: v1alpha2.WorkflowTaskStatePending}
		if i == 0 {
			st.State = v1alpha2.WorkflowTaskStateWaitingForAgent
		}
		wf.Status.Tasks = append(wf.Status.Tasks, st)
	}
	wf.Status.Conditions = []metav1.Condition{{Type: v1alpha2.WorkflowConditionSucceeded, Status: metav1.ConditionUnknown, Reason: v1alpha2.ReasonPending, LastTransitionTime: metav1.NewTime(testNow)}}
	return wf
}

func hardwareTask() v1alpha2.WorkflowTask {
	return v1alpha2.WorkflowTask{
		Name:    "install",
		Target:  v1alpha2.WorkflowTaskTarget{HardwareRef: &v1alpha2.SimpleReference{Name: "hw"}},
		TaskRef: &v1alpha2.SimpleReference{Name: "install"},
	}
}

func rendered() v1alpha2.ActionStatus {
	const name = "stream"
	return v1alpha2.ActionStatus{
		Action: v1alpha2.Action{Name: name, Image: "alpine"},
		ID:     types.UID("action-" + name),
		State:  v1alpha2.ActionStatePending,
	}
}

// TestCheckInRendersOnCheckInTask verifies an Agent that checks in for a task rendered when it does
// (renderPolicy OnCheckIn) moves the task from WaitingForAgent to Running, with engine.CheckIn: only then
// does the Tink controller render it. Without the call the task never renders.
func TestCheckInRendersOnCheckInTask(t *testing.T) {
	task := hardwareTask()
	task.RenderPolicy = v1alpha2.RenderPolicyOnCheckIn
	wf := workflowOf("wf", task)
	wf.Status.Tasks[0].AgentID = "agent-1"
	b := newFakeBackend(wf)
	h := testHandler(b)

	// The task has no Action yet, so the Agent is told to poll again.
	_, err := h.GetAction(context.Background(), &proto.ActionRequest{AgentId: toPtr("agent-1")})
	if status.Code(err) != codes.NotFound {
		t.Fatalf("GetAction before rendering: err = %v, want NotFound", err)
	}
	got := b.workflow("default", "wf")
	if st := got.Status.Tasks[0]; st.State != v1alpha2.WorkflowTaskStateRunning || st.StartTime == nil {
		t.Errorf("task = %+v, want Running with a start time after the Agent checked in", st)
	}
	if got.Status.StartTime == nil || !got.Status.StartTime.Time.Equal(testNow) {
		t.Errorf("status.startTime = %v, want the check-in time", got.Status.StartTime)
	}

	// The controller renders the task; the next poll serves its Action.
	got.Status.Tasks[0].Actions = []v1alpha2.ActionStatus{rendered()}
	b.workflows[types.NamespacedName{Namespace: "default", Name: "wf"}] = got
	resp, err := h.GetAction(context.Background(), &proto.ActionRequest{AgentId: toPtr("agent-1")})
	if err != nil {
		t.Fatalf("GetAction after rendering: %v", err)
	}
	if resp.GetWorkflowId() != "default/wf" || resp.GetTaskId() != "task-install" || resp.GetActionId() != "action-stream" || resp.GetImage() != "alpine" {
		t.Errorf("response = %v, want the rendered Action by its IDs", resp)
	}
	if act := b.workflow("default", "wf").Status.Tasks[0].Actions[0]; act.State != v1alpha2.ActionStateRunning || act.StartTime == nil {
		t.Errorf("action = %+v, want Running once served", act)
	}
}

// TestServeWritesTheWorkflow verifies an Action is served only after the Workflow it was read from was
// written, even when the Action runs already: a Workflow read from a stale cache, in which the Action
// finished, conflicts, and the Agent is told to retry rather than run the Action again.
func TestServeWritesTheWorkflow(t *testing.T) {
	wf := workflowOf("wf", hardwareTask())
	wf.Status.Tasks[0].AgentID = "agent-1"
	wf.Status.Tasks[0].State = v1alpha2.WorkflowTaskStateRunning
	wf.Status.Tasks[0].Actions = []v1alpha2.ActionStatus{rendered()}
	wf.Status.Tasks[0].Actions[0].State = v1alpha2.ActionStateRunning
	wf.Status.StartTime = &metav1.Time{Time: testNow}

	b := newFakeBackend(wf)
	b.writeErr = apierrors.NewConflict(schema.GroupResource{Group: "tinkerbell.org", Resource: "workflows"}, "wf", errors.New("stale"))
	resp, err := testHandler(b).GetAction(context.Background(), &proto.ActionRequest{AgentId: toPtr("agent-1")})
	if status.Code(err) != codes.Aborted || resp != nil {
		t.Fatalf("GetAction = %v, %v; want Aborted and no Action", resp, err)
	}

	b.writeErr = nil
	if _, err := testHandler(b).GetAction(context.Background(), &proto.ActionRequest{AgentId: toPtr("agent-1")}); err != nil {
		t.Fatalf("a running Action is served again after a restart: %v", err)
	}
	if b.writes != 2 {
		t.Errorf("writes = %d, want one for each Action served", b.writes)
	}
}
