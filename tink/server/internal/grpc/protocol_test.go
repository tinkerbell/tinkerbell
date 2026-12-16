package grpc

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	"github.com/tinkerbell/tinkerbell/api/conversion"
	"github.com/tinkerbell/tinkerbell/api/v1alpha1/tinkerbell"
	v1alpha2 "github.com/tinkerbell/tinkerbell/api/v1alpha2/tinkerbell"
	"github.com/tinkerbell/tinkerbell/api/v1alpha2/tinkerbell/bmc"
	"github.com/tinkerbell/tinkerbell/pkg/data"
	"github.com/tinkerbell/tinkerbell/pkg/proto"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/testing/protocmp"
	"google.golang.org/protobuf/types/known/timestamppb"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
)

// twoAgentWorkflow is a Workflow created through v1alpha1, whose Template has a task on each of two
// Agents, as the v1alpha1 engine rendered it.
func twoAgentWorkflow() *tinkerbell.Workflow {
	return &tinkerbell.Workflow{
		ObjectMeta: metav1.ObjectMeta{Name: "wf", Namespace: "default"},
		Spec:       tinkerbell.WorkflowSpec{TemplateRef: "tpl", HardwareRef: "hw"},
		Status: tinkerbell.WorkflowStatus{
			State:         tinkerbell.WorkflowStatePending,
			AgentID:       "agent-1",
			GlobalTimeout: 600,
			Tasks: []tinkerbell.Task{
				{
					ID: "t0", Name: "first", AgentID: "agent-1",
					Actions: []tinkerbell.Action{
						{ID: "a0", Name: "a0", Image: "alpine", Timeout: 60, State: tinkerbell.WorkflowStatePending},
						{ID: "a1", Name: "a1", Image: "alpine", Timeout: 60, State: tinkerbell.WorkflowStatePending},
					},
				},
				{
					ID: "t1", Name: "second", AgentID: "agent-2",
					Actions: []tinkerbell.Action{{ID: "b0", Name: "b0", Image: "busybox", Command: []string{"sh", "-c", "true"}, State: tinkerbell.WorkflowStatePending}},
				},
			},
		},
	}
}

func report(agent, task, action, name string, state proto.ActionStatusRequest_StateType, message string) *proto.ActionStatusRequest {
	return &proto.ActionStatusRequest{
		WorkflowId:        toPtr("default/wf"),
		AgentId:           toPtr(agent),
		TaskId:            toPtr(task),
		ActionId:          toPtr(action),
		ActionName:        toPtr(name),
		ActionState:       toPtr(state),
		ExecutionStart:    timestamppb.New(time.Unix(1_700_000_000, 0)),
		ExecutionStop:     timestamppb.New(time.Unix(1_700_000_030, 0)),
		ExecutionDuration: toPtr("30s"),
		Message:           &proto.ActionMessage{Message: toPtr(message)},
	}
}

// TestAgentProtocolV1Alpha1View runs a v1alpha1 Workflow with two Agents through the agent protocol and
// checks its status as v1alpha1 clients, such as Cluster API Provider Tinkerbell, read it at each step.
func TestAgentProtocolV1Alpha1View(t *testing.T) {
	backend := &mockBackendReadWriter{workflowV2: toV2Workflow(twoAgentWorkflow())}
	h := &Handler{Logger: logr.Discard(), Backend: backend, NowFunc: time.Now}
	ctx := context.Background()
	view := func() *tinkerbell.Workflow { return toV1Workflow(backend.workflowV2) }
	getAction := func(agent string) *proto.ActionResponse {
		t.Helper()
		resp, err := h.GetAction(ctx, &proto.ActionRequest{AgentId: toPtr(agent)})
		if err != nil {
			t.Fatalf("GetAction(%s): %v", agent, err)
		}
		return resp
	}
	reportOK := func(r *proto.ActionStatusRequest) {
		t.Helper()
		if _, err := h.ReportActionStatus(ctx, r); err != nil {
			t.Fatalf("ReportActionStatus: %v", err)
		}
	}
	type state struct {
		State        tinkerbell.WorkflowState
		AgentID      string
		CurrentState *tinkerbell.CurrentState
		Actions      []tinkerbell.WorkflowState
	}
	check := func(step string, want state) {
		t.Helper()
		v := view()
		got := state{State: v.Status.State, AgentID: v.Status.AgentID, CurrentState: v.Status.CurrentState}
		for _, task := range v.Status.Tasks {
			for _, a := range task.Actions {
				got.Actions = append(got.Actions, a.State)
			}
		}
		if d := cmp.Diff(want, got); d != "" {
			t.Errorf("%s (-want +got):\n%s", step, d)
		}
	}
	const (
		pending = tinkerbell.WorkflowStatePending
		running = tinkerbell.WorkflowStateRunning
		success = tinkerbell.WorkflowStateSuccess
	)

	resp := getAction("agent-1")
	if resp.GetActionId() != "a0" || resp.GetTaskId() != "t0" || resp.GetWorkflowId() != "default/wf" || resp.GetTimeout() != 60 {
		t.Fatalf("first action = %v", resp)
	}
	// The Action runs from the moment the Agent is given it: the Workflow is Running, whatever the Agent
	// has not reported yet.
	check("first action served", state{
		State: running, AgentID: "agent-1",
		CurrentState: &tinkerbell.CurrentState{AgentID: "agent-1", TaskID: "t0", TaskName: "first", ActionID: "a0", ActionName: "a0", State: running},
		Actions:      []tinkerbell.WorkflowState{running, pending, pending},
	})

	reportOK(report("agent-1", "t0", "a0", "a0", proto.ActionStatusRequest_RUNNING, ""))
	check("first action running", state{
		State: running, AgentID: "agent-1",
		CurrentState: &tinkerbell.CurrentState{AgentID: "agent-1", TaskID: "t0", TaskName: "first", ActionID: "a0", ActionName: "a0", State: running},
		Actions:      []tinkerbell.WorkflowState{running, pending, pending},
	})
	// A server restart re-serves the running action.
	if resp := getAction("agent-1"); resp.GetActionId() != "a0" {
		t.Fatalf("re-served action = %v", resp)
	}

	reportOK(report("agent-1", "t0", "a0", "a0", proto.ActionStatusRequest_SUCCESS, ""))
	if resp := getAction("agent-1"); resp.GetActionId() != "a1" {
		t.Fatalf("second action = %v", resp)
	}
	reportOK(report("agent-1", "t0", "a1", "a1", proto.ActionStatusRequest_RUNNING, ""))
	reportOK(report("agent-1", "t0", "a1", "a1", proto.ActionStatusRequest_SUCCESS, ""))
	// The first task is done: the Workflow is on the second task's Agent straight away, waiting for it to pick
	// the task up. v1alpha1 clients read that Agent as currentState.agentID too.
	check("first task done", state{
		State: pending, AgentID: "agent-2",
		CurrentState: &tinkerbell.CurrentState{AgentID: "agent-2", TaskID: "t1", TaskName: "second", ActionID: "b0", ActionName: "b0", State: pending},
		Actions:      []tinkerbell.WorkflowState{success, success, pending},
	})
	if _, err := h.GetAction(ctx, &proto.ActionRequest{AgentId: toPtr("agent-1")}); status.Code(err) != codes.NotFound {
		t.Fatalf("the first Agent has nothing left; err = %v", err)
	}

	resp = getAction("agent-2")
	if resp.GetActionId() != "b0" || resp.GetTaskId() != "t1" {
		t.Fatalf("second task action = %v", resp)
	}
	// The v1alpha1 command is the executable followed by its arguments.
	if d := cmp.Diff([]string{"sh", "-c", "true"}, resp.GetCommand()); d != "" {
		t.Errorf("command (-want +got):\n%s", d)
	}
	reportOK(report("agent-2", "t1", "b0", "b0", proto.ActionStatusRequest_RUNNING, ""))
	reportOK(report("agent-2", "t1", "b0", "b0", proto.ActionStatusRequest_SUCCESS, "done"))
	// The last action of the last task, which has no boot operations to run after it: the Workflow succeeded.
	check("last action done", state{
		State: success, AgentID: "agent-2",
		CurrentState: &tinkerbell.CurrentState{AgentID: "agent-2", TaskID: "t1", TaskName: "second", ActionID: "b0", ActionName: "b0", State: success},
		Actions:      []tinkerbell.WorkflowState{success, success, success},
	})
	v := view()
	a := v.Status.Tasks[1].Actions[0]
	if a.Message != "done" || a.ExecutionDuration != "30s" || a.ExecutionStart == nil || a.ExecutionStop == nil {
		t.Errorf("reported action = %+v", a)
	}
}

func TestReportActionStatusFailure(t *testing.T) {
	for _, tc := range []struct {
		state proto.ActionStatusRequest_StateType
		want  tinkerbell.WorkflowState
	}{
		{proto.ActionStatusRequest_FAILED, tinkerbell.WorkflowStateFailed},
		{proto.ActionStatusRequest_TIMEOUT, tinkerbell.WorkflowStateTimeout},
	} {
		t.Run(tc.state.String(), func(t *testing.T) {
			wf := twoAgentWorkflow()
			wf.Status.State = tinkerbell.WorkflowStateRunning
			backend := &mockBackendReadWriter{workflowV2: toV2Workflow(wf)}
			h := &Handler{Logger: logr.Discard(), Backend: backend}
			if _, err := h.ReportActionStatus(context.Background(), report("agent-1", "t0", "a0", "a0", tc.state, "disk not found")); err != nil {
				t.Fatal(err)
			}
			if got := toV1Workflow(backend.workflowV2).Status.State; got != tc.want {
				t.Errorf("state = %s, want %s", got, tc.want)
			}
			cond := apimeta.FindStatusCondition(backend.workflowV2.Status.Conditions, v1alpha2.WorkflowConditionSucceeded)
			if cond == nil || cond.Status != metav1.ConditionFalse || cond.Message != `action "a0" of task "first": `+lower(tc.want)+`: disk not found` {
				t.Errorf("Succeeded condition = %+v", cond)
			}
		})
	}
}

func lower(s tinkerbell.WorkflowState) string {
	return strings.ToLower(string(s))
}

func TestReportActionStatusInvalidState(t *testing.T) {
	backend := &mockBackendReadWriter{workflowV2: toV2Workflow(twoAgentWorkflow())}
	h := &Handler{Logger: logr.Discard(), Backend: backend}
	if _, err := h.ReportActionStatus(context.Background(), report("agent-1", "t0", "a0", "a0", proto.ActionStatusRequest_UNSPECIFIED, "")); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("err = %v, want InvalidArgument: an unknown state would look like a new Workflow", err)
	}
	if backend.workflowUpdates != 0 {
		t.Errorf("updates = %d, want none", backend.workflowUpdates)
	}
}

// TestReportActionStatusPreparing verifies reports are stale while boot options run between tasks.
func TestReportActionStatusPreparing(t *testing.T) {
	wf := toV2Workflow(twoAgentWorkflow())
	wf.Status.Tasks[0].State = v1alpha2.WorkflowTaskStatePreparing
	backend := &mockBackendReadWriter{workflowV2: wf}
	h := &Handler{Logger: logr.Discard(), Backend: backend}
	if _, err := h.ReportActionStatus(context.Background(), report("agent-1", "t0", "a0", "a0", proto.ActionStatusRequest_RUNNING, "")); status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("err = %v, want FailedPrecondition", err)
	}
	if _, err := h.ReportActionStatus(context.Background(), report("agent-1", "t0", "a0", "a0", proto.ActionStatusRequest_SUCCESS, "")); err != nil {
		t.Fatalf("a completion report is acknowledged: %v", err)
	}
	if backend.workflowUpdates != 0 {
		t.Errorf("updates = %d, want none", backend.workflowUpdates)
	}
}

// nativeWorkflow is a native Workflow, rendered, with a task on each of two Agents. Its first task waits
// for its Agent.
func nativeWorkflow(first, second *v1alpha2.Boot) *v1alpha2.Workflow {
	hw := &v1alpha2.WorkflowTaskTarget{HardwareRef: &v1alpha2.SimpleReference{Name: "hw"}}
	action := func(id string) v1alpha2.ActionStatus {
		return v1alpha2.ActionStatus{
			Action: v1alpha2.Action{Name: id, Image: "alpine", Command: "/bin/sh", Args: []string{"-c", "echo " + id}, Env: map[string]string{"A": id, "T": "task"}, Volumes: []v1alpha2.Volume{"/t:/t", "/a:/a"}, Namespaces: v1alpha2.Namespaces{Network: "host"}, TimeoutSeconds: toPtr(int64(30))},
			ID:     types.UID("id-" + id),
			State:  v1alpha2.ActionStatePending,
		}
	}
	return &v1alpha2.Workflow{
		ObjectMeta: metav1.ObjectMeta{Name: "wf", Namespace: "default"},
		Spec: v1alpha2.WorkflowSpec{Tasks: []v1alpha2.WorkflowTask{
			{Name: "t0", Target: *hw.DeepCopy(), TaskRef: &v1alpha2.SimpleReference{Name: "t0"}, Boot: first},
			{Name: "t1", Target: *hw.DeepCopy(), TaskRef: &v1alpha2.SimpleReference{Name: "t1"}, Boot: second},
		}},
		Status: v1alpha2.WorkflowStatus{
			Conditions: []metav1.Condition{{Type: v1alpha2.WorkflowConditionSucceeded, Status: metav1.ConditionUnknown, Reason: v1alpha2.ReasonPending}},
			Tasks: []v1alpha2.WorkflowTaskStatus{
				{Name: "t0", ID: "t0", AgentID: "agent-1", State: v1alpha2.WorkflowTaskStateWaitingForAgent, Actions: []v1alpha2.ActionStatus{action("a0")}},
				{Name: "t1", ID: "t1", AgentID: "agent-2", State: v1alpha2.WorkflowTaskStatePending, Actions: []v1alpha2.ActionStatus{action("b0")}},
			},
		},
	}
}

func TestGetActionNative(t *testing.T) {
	backend := &mockBackendReadWriter{workflowV2: nativeWorkflow(nil, nil)}
	h := &Handler{Logger: logr.Discard(), Backend: backend}
	resp, err := h.GetAction(context.Background(), &proto.ActionRequest{AgentId: toPtr("agent-1")})
	if err != nil {
		t.Fatal(err)
	}
	want := &proto.ActionResponse{
		WorkflowId:  toPtr("default/wf"),
		TaskId:      toPtr("t0"),
		AgentId:     toPtr("agent-1"),
		ActionId:    toPtr("id-a0"),
		Name:        toPtr("a0"),
		Image:       toPtr("alpine"),
		Timeout:     toPtr(int64(30)),
		Command:     []string{"/bin/sh", "-c", "echo a0"},
		Volumes:     []string{"/t:/t", "/a:/a"},
		Environment: []string{"A=a0", "T=task"},
		Pid:         toPtr(""),
		Namespaces:  &proto.Namespaces{Network: toPtr("host"), Pid: toPtr("")},
	}
	if d := cmp.Diff(want, resp, protocmp.Transform()); d != "" {
		t.Errorf("response (-want +got):\n%s", d)
	}
	// The Agent was given the Action, which runs from now on, and with it its task.
	st := backend.workflowV2.Status
	if st.Tasks[0].State != v1alpha2.WorkflowTaskStateRunning || st.Tasks[0].Actions[0].State != v1alpha2.ActionStateRunning || st.StartTime == nil {
		t.Errorf("status = %+v, want the first task and its Action Running, the Workflow started", st)
	}
}

// TestGetActionNoTimeout verifies an Action without a timeout (timeoutSeconds 0 or unset) is served with
// none: the Agent applies no deadline to a timeout of 0.
func TestGetActionNoTimeout(t *testing.T) {
	wf := nativeWorkflow(nil, nil)
	wf.Status.Tasks[0].Actions[0].TimeoutSeconds = nil
	h := &Handler{Logger: logr.Discard(), Backend: &mockBackendReadWriter{workflowV2: wf}}
	resp, err := h.GetAction(context.Background(), &proto.ActionRequest{AgentId: toPtr("agent-1")})
	if err != nil {
		t.Fatal(err)
	}
	if resp.Timeout == nil || resp.GetTimeout() != 0 {
		t.Errorf("timeout = %v, want 0, no deadline", resp.Timeout)
	}
}

// TestNativeTaskHandOff verifies a task's last action hands the Workflow to the next task's Agent
// straight away, unless boot operations must run in between, which the controller does while the task
// is Finishing or the next one Preparing.
func TestNativeTaskHandOff(t *testing.T) {
	toggle := &v1alpha2.Boot{NetbootPolicy: v1alpha2.NetbootPolicyEnabledDuringTask}
	tests := map[string]struct {
		first, second *v1alpha2.Boot
		wantFirst     v1alpha2.WorkflowTaskState
		wantSecond    v1alpha2.WorkflowTaskState
	}{
		"no boot options":                 {wantFirst: v1alpha2.WorkflowTaskStateSucceeded, wantSecond: v1alpha2.WorkflowTaskStateWaitingForAgent},
		"first task undoes its netboot":   {first: toggle, wantFirst: v1alpha2.WorkflowTaskStateFinishing, wantSecond: v1alpha2.WorkflowTaskStatePending},
		"second task prepares its boot":   {second: toggle, wantFirst: v1alpha2.WorkflowTaskStateSucceeded, wantSecond: v1alpha2.WorkflowTaskStatePreparing},
		"netboot needs nothing undone":    {first: &v1alpha2.Boot{Method: v1alpha2.BootMethodNetboot}, wantFirst: v1alpha2.WorkflowTaskStateSucceeded, wantSecond: v1alpha2.WorkflowTaskStateWaitingForAgent},
		"isoboot ejects after the task":   {first: &v1alpha2.Boot{Method: v1alpha2.BootMethodISOBoot, ISOBoot: &v1alpha2.ISOBoot{URL: "http://x/y.iso"}}, wantFirst: v1alpha2.WorkflowTaskStateFinishing, wantSecond: v1alpha2.WorkflowTaskStatePending},
		"second task boots in customboot": {second: &v1alpha2.Boot{Method: v1alpha2.BootMethodCustomBoot, CustomBoot: &v1alpha2.CustomBoot{PreOperations: []bmc.Operation{{Power: toPtr(bmc.PowerOperationOn)}}}}, wantFirst: v1alpha2.WorkflowTaskStateSucceeded, wantSecond: v1alpha2.WorkflowTaskStatePreparing},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			wf := nativeWorkflow(tt.first, tt.second)
			wf.Status.Tasks[0].State = v1alpha2.WorkflowTaskStateRunning
			backend := &mockBackendReadWriter{workflowV2: wf}
			h := &Handler{Logger: logr.Discard(), Backend: backend}
			if _, err := h.ReportActionStatus(context.Background(), report("agent-1", "t0", "id-a0", "a0", proto.ActionStatusRequest_SUCCESS, "")); err != nil {
				t.Fatal(err)
			}
			got := backend.workflowV2.Status
			if got.Tasks[0].State != tt.wantFirst || got.Tasks[1].State != tt.wantSecond {
				t.Errorf("tasks %s, %s; want %s, %s", got.Tasks[0].State, got.Tasks[1].State, tt.wantFirst, tt.wantSecond)
			}
		})
	}
}

// TestEnrollCompatibilityWorkflow verifies rule set enrollment stores the Workflow exactly as the v1alpha1
// Workflow it created before would have been stored: in v1alpha1 compatibility mode.
func TestEnrollCompatibilityWorkflow(t *testing.T) {
	var created *v1alpha2.Workflow
	caps := &captureCreator{created: &created, rs: []tinkerbell.WorkflowRuleSet{{
		ObjectMeta: metav1.ObjectMeta{Name: "rs", Namespace: "tink", UID: "rs-uid"},
		Spec: tinkerbell.WorkflowRuleSetSpec{
			Rules: []string{`{"chassis": {"serial": ["12345"]}}`},
			Workflow: tinkerbell.WorkflowRuleSetWorkflow{
				Disabled: toPtr(true),
				Template: tinkerbell.TemplateConfig{Ref: "provision", AgentValue: "device_1", KVs: map[string]string{"site": "lab"}},
			},
		},
	}}}
	h := &Handler{
		Logger:           logr.Discard(),
		Backend:          &mockBackendReadWriter{},
		AutoCapabilities: AutoCapabilities{Enrollment: AutoEnrollment{Enabled: true, WorkflowRuleSetLister: caps, WorkflowCreator: caps}},
	}
	hw := toV2Hardware(&tinkerbell.Hardware{
		ObjectMeta: metav1.ObjectMeta{Name: "hw", Namespace: "tink"},
		Spec:       tinkerbell.HardwareSpec{Auto: tinkerbell.AutoCapabilities{EnrollmentEnabled: true}},
	})
	attr := convert(&proto.AgentAttributes{Chassis: &proto.Chassis{Serial: toPtr("12345")}})
	if err := h.enroll(context.Background(), "agent-1", attr, hw); status.Code(err) != codes.NotFound {
		t.Fatalf("err = %v, want NotFound until the Workflow renders", err)
	}
	if created == nil {
		t.Fatal("no Workflow created")
	}

	// The v1alpha2 Workflow runs the Template in compatibility mode.
	if created.Annotations[conversion.AnnotationTemplate] != "provision" || len(created.Spec.Tasks) != 1 || created.Spec.Tasks[0].TaskRef != nil {
		t.Errorf("not a compatibility mode Workflow: %+v", created)
	}
	if ref := created.Spec.Tasks[0].Target.HardwareRef; ref == nil || ref.Name != "hw" {
		t.Errorf("hardwareRef = %+v", ref)
	}

	// v1alpha1 clients read the Workflow the v1alpha1 server created.
	want := &tinkerbell.Workflow{
		TypeMeta: metav1.TypeMeta{APIVersion: "tinkerbell.org/v1alpha1", Kind: "Workflow"},
		ObjectMeta: metav1.ObjectMeta{
			Name: "enrollment-agent-1", Namespace: "tink",
			Labels:          map[string]string{"tinkerbell.org/auto-enrollment": "true"},
			OwnerReferences: []metav1.OwnerReference{{APIVersion: "tinkerbell.org/v1alpha1", Kind: "WorkflowRuleSet", Name: "rs", UID: "rs-uid"}},
		},
		Spec: tinkerbell.WorkflowSpec{
			TemplateRef: "provision",
			HardwareRef: "hw",
			Disabled:    toPtr(true),
			HardwareMap: map[string]string{"device_1": "agent-1", "site": "lab"},
		},
	}
	if d := cmp.Diff(want, toV1Workflow(created), cmpopts.EquateEmpty()); d != "" {
		t.Errorf("Workflow as v1alpha1 (-want +got):\n%s", d)
	}
}

type captureCreator struct {
	created **v1alpha2.Workflow
	rs      []tinkerbell.WorkflowRuleSet
}

func (c *captureCreator) ListWorkflowRuleSets(context.Context, data.WorkflowFilter) ([]tinkerbell.WorkflowRuleSet, error) {
	return c.rs, nil
}

func (c *captureCreator) CreateWorkflow(_ context.Context, wf *v1alpha2.Workflow) error {
	*c.created = wf.DeepCopy()
	return nil
}

// TestDiscoverV1Alpha1View verifies discovered Hardware reads through v1alpha1 as the Hardware the
// v1alpha1 server discovered: an interface per MAC address, which does not netboot, and the disks.
func TestDiscoverV1Alpha1View(t *testing.T) {
	var created *v1alpha2.Hardware
	h := &Handler{
		Logger: logr.Discard(),
		AutoCapabilities: AutoCapabilities{Discovery: AutoDiscovery{
			Enabled: true, Namespace: "tink",
			HardwareFilterer: &mockBackendReadWriter{hardwareErr: notFoundError{}},
			HardwareCreator: createHardwareFunc(func(_ context.Context, hw *v1alpha2.Hardware) error {
				created = hw.DeepCopy()
				return nil
			}),
		}},
	}
	attrs := convert(&proto.AgentAttributes{
		Network: []*proto.Network{{Name: toPtr("eth0"), Mac: toPtr("00:11:22:AA:BB:CC")}, {Name: toPtr("ib0"), Mac: toPtr("00:00:00:00:fe:80:00:00:00:00:00:00:02:00:5e:10:00:00:00:01")}},
		Block:   []*proto.Block{{Name: toPtr("sda"), SizeBytes: toPtr(int64(1 << 30))}, {Name: toPtr("loop0")}},
	})
	if _, err := h.Discover(context.Background(), "agent-1", attrs); err != nil {
		t.Fatal(err)
	}
	if created == nil {
		t.Fatal("no Hardware created")
	}
	v1 := &tinkerbell.Hardware{}
	if err := v1.ConvertFrom(created); err != nil {
		t.Fatal(err)
	}
	if len(v1.Spec.Interfaces) != 1 || v1.Spec.Interfaces[0].DHCP == nil || v1.Spec.Interfaces[0].DHCP.MAC != "00:11:22:aa:bb:cc" {
		t.Fatalf("interfaces = %+v, want the 48-bit MAC address, in lower case", v1.Spec.Interfaces)
	}
	if nb := v1.Spec.Interfaces[0].Netboot; nb != nil && nb.AllowPXE != nil && *nb.AllowPXE {
		t.Errorf("netboot = %+v, want it not allowed", nb)
	}
	if d := cmp.Diff([]tinkerbell.Disk{{Device: "/dev/sda"}}, v1.Spec.Disks); d != "" {
		t.Errorf("disks (-want +got):\n%s", d)
	}
	if v1.Spec.AgentID != "agent-1" || v1.Labels["tinkerbell.org/auto-discovered"] != "true" {
		t.Errorf("hardware = %+v", v1.ObjectMeta)
	}
}

// TestStaleReports verifies a retried report of a finished action, or one for a task the Workflow has moved
// on from, does not hand the Workflow over again.
func TestStaleReports(t *testing.T) {
	wf := twoAgentWorkflow()
	wf.Status.State = tinkerbell.WorkflowStateRunning
	for i := range wf.Status.Tasks[0].Actions {
		wf.Status.Tasks[0].Actions[i].State = tinkerbell.WorkflowStateSuccess
	}
	// The second task runs.
	wf.Status.AgentID = "agent-2"
	wf.Status.Tasks[1].Actions[0].State = tinkerbell.WorkflowStateRunning
	wf.Status.CurrentState = &tinkerbell.CurrentState{AgentID: "agent-2", TaskID: "t1", TaskName: "second", ActionID: "b0", ActionName: "b0", State: tinkerbell.WorkflowStateRunning}

	for name, tc := range map[string]struct {
		req      *proto.ActionStatusRequest
		wantCode codes.Code
	}{
		"retried success of the first task's last action": {req: report("agent-1", "t0", "a1", "a1", proto.ActionStatusRequest_SUCCESS, ""), wantCode: codes.OK},
		"late running report for the first task":          {req: report("agent-1", "t0", "a0", "a0", proto.ActionStatusRequest_RUNNING, ""), wantCode: codes.FailedPrecondition},
		"late failure for the first task":                 {req: report("agent-1", "t0", "a0", "a0", proto.ActionStatusRequest_FAILED, ""), wantCode: codes.OK},
	} {
		t.Run(name, func(t *testing.T) {
			backend := &mockBackendReadWriter{workflowV2: toV2Workflow(wf)}
			h := &Handler{Logger: logr.Discard(), Backend: backend}
			if _, err := h.ReportActionStatus(context.Background(), tc.req); status.Code(err) != tc.wantCode {
				t.Fatalf("err = %v, want %s", err, tc.wantCode)
			}
			if backend.workflowUpdates != 0 {
				t.Errorf("updates = %d, want none", backend.workflowUpdates)
			}
		})
	}

	// The current task's reports are recorded.
	backend := &mockBackendReadWriter{workflowV2: toV2Workflow(wf)}
	h := &Handler{Logger: logr.Discard(), Backend: backend}
	if _, err := h.ReportActionStatus(context.Background(), report("agent-2", "t1", "b0", "b0", proto.ActionStatusRequest_SUCCESS, "")); err != nil {
		t.Fatal(err)
	}
	if got := toV1Workflow(backend.workflowV2).Status.State; got != tinkerbell.WorkflowStateSuccess {
		t.Errorf("state = %s, want SUCCESS", got)
	}
}
