package workflow

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	v1alpha2 "github.com/tinkerbell/tinkerbell/api/v1alpha2/tinkerbell"
	"github.com/tinkerbell/tinkerbell/api/v1alpha2/tinkerbell/bmc"
	"github.com/tinkerbell/tinkerbell/tink/internal/engine"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

func TestRenderNative(t *testing.T) {
	wf := nativeWorkflow()
	h := newHarness(t, wf, nativeReferences(), append(nativeTasks(), nativeHardware())...)
	h.reconcile()
	got := h.get().Status

	// The first task has no boot options: its Agent is waited for straight away. The second renders
	// to nothing and succeeds.
	wantTasks := []v1alpha2.WorkflowTaskStatus{
		{
			Name: "task-a", AgentID: "agent-hw", State: v1alpha2.WorkflowTaskStateWaitingForAgent,
			Actions: []v1alpha2.ActionStatus{
				{
					Action: v1alpha2.Action{
						Name: "a1", Image: "alpine", Command: "/bin/sh", Args: []string{"-c", "echo y"},
						Env: map[string]string{
							// Task < Workflow < Workflow Task < Action.
							"T": "y", "SHARED": "extra", "G": "gv",
							"UD":  "#cloud-config", // the backend's rendering of the Hardware
							"WF":  "v-agent-hw",    // the Workflow, rendered with the task's Hardware
							"REF": "zz",
						},
						Volumes:        []v1alpha2.Volume{"/t:/t", "/g:/g", "/e:/e"},
						TimeoutSeconds: valueToPointer(int64(60)),
					},
					State: v1alpha2.ActionStatePending,
				},
				// a2 renders its if to false and is skipped.
				{
					Action: v1alpha2.Action{
						Name: "a3", Image: "alpine", If: "TRUE",
						Env:     map[string]string{"T": "y", "SHARED": "extra", "G": "gv"},
						Volumes: []v1alpha2.Volume{"/t:/t", "/g:/g", "/e:/e"},
					},
					State: v1alpha2.ActionStatePending,
				},
			},
		},
		{Name: "task-b", AgentID: "agent-2", State: v1alpha2.WorkflowTaskStateSucceeded, Reason: engine.ReasonSkipped},
	}
	if d := cmp.Diff(wantTasks, got.Tasks, ignoreIDs, cmpopts.IgnoreFields(v1alpha2.WorkflowTaskStatus{}, "ID", "Message", "EndTime"), cmpopts.EquateEmpty()); d != "" {
		t.Errorf("tasks (-want +got):\n%s", d)
	}
	for _, tk := range got.Tasks {
		if tk.ID == "" {
			t.Errorf("task %s has no ID", tk.Name)
		}
		for _, a := range tk.Actions {
			if a.ID == "" {
				t.Errorf("action %s has no ID", a.Name)
			}
		}
	}
	if c := condition(h.get(), v1alpha2.TemplateRenderedSuccess); c == nil || c.Status != metav1.ConditionTrue || c.Reason != engine.ReasonRendered {
		t.Errorf("TemplateRenderedSuccess = %+v, want True/%s", c, engine.ReasonRendered)
	}
	if c := condition(h.get(), v1alpha2.WorkflowConditionSucceeded); c == nil || c.Status != metav1.ConditionUnknown {
		t.Errorf("Succeeded = %+v, want Unknown while the Workflow runs", c)
	}
	// Rendering the Workflow does not start it: nothing ran, and no Agent took the task.
	if engine.Started(h.get()) {
		t.Error("a Workflow waiting for its Agent has not started")
	}
}

func TestRenderNativeErrors(t *testing.T) {
	tests := map[string]struct {
		mutate  func(*v1alpha2.Workflow)
		wantErr string
	}{
		"task without a taskRef": {
			mutate:  func(wf *v1alpha2.Workflow) { wf.Spec.Tasks[1].TaskRef = nil },
			wantErr: "no taskRef",
		},
		"missing Task": {
			mutate:  func(wf *v1alpha2.Workflow) { wf.Spec.Tasks[1].TaskRef.Name = "missing" },
			wantErr: "missing",
		},
		"no Agent": {
			mutate:  func(wf *v1alpha2.Workflow) { wf.Spec.Tasks[1].Target.AgentID = "" },
			wantErr: "no agentID",
		},
		"template error": {
			mutate:  func(wf *v1alpha2.Workflow) { wf.Spec.Env["BAD"] = "{{ .nope.nope }}" },
			wantErr: "rendering workflow",
		},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			wf := nativeWorkflow()
			tt.mutate(wf)
			r := NewReconciler(GetFakeClientBuilder().WithObjects(append(nativeTasks(), nativeHardware())...).Build(), nativeReferences())
			_, err := r.renderTasks(context.Background(), wf, []int{0, 1})
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("err = %v, want it to contain %q", err, tt.wantErr)
			}
		})
	}
}

// TestNativeBootOptionsPerTask runs boot options around the second task of a native Workflow: netboot is
// allowed and the machine netbooted before it, and netboot disallowed after it.
func TestNativeBootOptionsPerTask(t *testing.T) {
	wf := nativeWorkflow()
	wf.Spec.Tasks[1].Target = v1alpha2.WorkflowTaskTarget{HardwareRef: &v1alpha2.SimpleReference{Name: "hw1"}}
	wf.Spec.Tasks[1].TaskRef.Name = "task-a"
	wf.Spec.Tasks[1].Boot = &v1alpha2.Boot{Method: v1alpha2.BootMethodNetboot, NetbootPolicy: v1alpha2.NetbootPolicyEnabledDuringTask}
	h := newHarness(t, wf, nativeReferences(), append(nativeTasks(), nativeHardware())...)
	netboot := func() bool {
		t.Helper()
		hw := &v1alpha2.Hardware{}
		if err := h.c.Get(context.Background(), types.NamespacedName{Name: "hw1", Namespace: "default"}, hw); err != nil {
			t.Fatal(err)
		}
		d := hw.Spec.NetworkInterfaces[mac1].Netboot.Disabled
		return d != nil && !*d
	}

	// The first task has no boot options: its Agent is waited for straight away.
	h.reconcile()
	if got := h.get().Status.Tasks[0]; got.State != v1alpha2.WorkflowTaskStateWaitingForAgent || got.AgentID != "agent-hw" {
		t.Fatalf("task = %s on %s, want it waiting for agent-hw", got.State, got.AgentID)
	}
	// Its actions run; the Tink server moves the Workflow to the second task, whose boot options run first.
	h.agent(func(wf *v1alpha2.Workflow) { engine.Start(wf, metav1.NewTime(h.now)) })
	h.succeed()
	h.succeed()
	if got := h.get().Status.Tasks[0].State; got != v1alpha2.WorkflowTaskStateSucceeded {
		t.Fatalf("first task %s, want succeeded", got)
	}
	if netboot() {
		t.Fatal("netboot allowed before the second task prepares")
	}

	// Preparing allows netboot and netboots the machine with a Job of the second task.
	h.reconcile()
	if got := h.get().Status.Tasks[1].State; got != v1alpha2.WorkflowTaskStatePreparing {
		t.Fatalf("second task %s, want preparing", got)
	}
	if !netboot() {
		t.Error("netboot was not allowed before the task")
	}
	jobKey := types.NamespacedName{Name: "netboot-wf-1", Namespace: "default"}
	for i := 0; i < 8 && h.get().Status.Tasks[1].State == v1alpha2.WorkflowTaskStatePreparing; i++ {
		if job := completeJob(t, h.c, jobKey); job != nil && len(job.Spec.Operations) != 3 {
			t.Errorf("job spec = %+v", job.Spec)
		}
		h.reconcile()
	}
	if got := h.get().Status.Tasks[1].State; got != v1alpha2.WorkflowTaskStateWaitingForAgent {
		t.Fatalf("second task %s, want it waiting for its Agent", got)
	}

	// The second task succeeds: its netboot is disallowed again and the Workflow succeeds.
	h.agent(func(wf *v1alpha2.Workflow) { engine.Start(wf, metav1.NewTime(h.now)) })
	h.succeed()
	h.succeed()
	if got := h.get().Status.Tasks[1].State; got != v1alpha2.WorkflowTaskStateFinishing {
		t.Fatalf("second task %s, want finishing", got)
	}
	h.reconcile()
	if netboot() {
		t.Error("netboot was not disallowed after the task")
	}
	got := h.get()
	if !engine.Succeeded(got) || got.Status.Tasks[1].State != v1alpha2.WorkflowTaskStateSucceeded {
		t.Fatalf("Succeeded = %+v, task %s; want success", condition(got, v1alpha2.WorkflowConditionSucceeded), got.Status.Tasks[1].State)
	}
}

// TestNativeBootOptionsRendered verifies templated boot options are rendered with the task's Hardware.
func TestNativeBootOptionsRendered(t *testing.T) {
	wf := nativeWorkflow()
	wf.Spec.Tasks[0].Boot = &v1alpha2.Boot{Method: v1alpha2.BootMethodISOBoot, ISOBoot: &v1alpha2.ISOBoot{URL: "http://example.com/{{ .hardware.spec.agent.id }}.iso"}}
	h := newHarness(t, wf, nativeReferences(), append(nativeTasks(), nativeHardware())...)
	for range 3 {
		h.reconcile()
	}
	job := &bmc.Job{}
	if err := h.c.Get(context.Background(), types.NamespacedName{Name: "iso-mount-wf", Namespace: "default"}, job); err != nil {
		t.Fatal(err)
	}
	var urls []string
	for _, op := range job.Spec.Operations {
		if op.VirtualMedia != nil {
			urls = append(urls, op.VirtualMedia.URL)
		}
		if op.BootDevice != nil && op.BootDevice.Mode != bmc.BootDeviceModeUEFI {
			t.Errorf("boot device mode = %q; Hardware without a platform boots UEFI", op.BootDevice.Mode)
		}
	}
	if d := cmp.Diff([]string{"", "http://example.com/agent-hw.iso"}, urls); d != "" {
		t.Errorf("virtual media (-want +got):\n%s", d)
	}
}

func TestTaskTimeout(t *testing.T) {
	wf := nativeWorkflow()
	wf.Spec.Tasks[0].TimeoutSeconds = valueToPointer(int64(10))
	start := metav1.NewTime(TestTime.BeforeSec(1))
	wf.Status = v1alpha2.WorkflowStatus{
		StartTime: &start,
		Tasks: []v1alpha2.WorkflowTaskStatus{
			{Name: "task-a", ID: "t0", AgentID: "agent-hw", State: v1alpha2.WorkflowTaskStateRunning, StartTime: &start, Actions: []v1alpha2.ActionStatus{{Action: v1alpha2.Action{Name: "a1"}, ID: "a0", State: v1alpha2.ActionStateRunning, StartTime: &start}}},
			{Name: "task-b", ID: "t1", AgentID: "agent-2", State: v1alpha2.WorkflowTaskStatePending, Actions: []v1alpha2.ActionStatus{{Action: v1alpha2.Action{Name: "b1"}, ID: "a1", State: v1alpha2.ActionStatePending}}},
		},
		Conditions: []metav1.Condition{{Type: v1alpha2.WorkflowConditionSucceeded, Status: metav1.ConditionUnknown, Reason: v1alpha2.ReasonRunning, LastTransitionTime: start}},
	}
	h := newHarness(t, wf, fakeReferences{})
	h.now = TestTime.Now()

	if res := h.reconcile(); res.RequeueAfter != 9*time.Second {
		t.Errorf("RequeueAfter = %v, want what is left of the task's timeout", res.RequeueAfter)
	}
	h.now = h.now.Add(11 * time.Second)
	h.reconcile()
	got := h.get()
	c := condition(got, v1alpha2.WorkflowConditionSucceeded)
	if c == nil || c.Status != metav1.ConditionFalse || c.Reason != v1alpha2.ReasonTimedOut || !strings.Contains(c.Message, "task-a timed out") {
		t.Errorf("Succeeded = %+v, want False/%s naming the task", c, v1alpha2.ReasonTimedOut)
	}
	if got.Status.Tasks[0].State != v1alpha2.WorkflowTaskStateFailed || got.Status.Tasks[0].Reason != v1alpha2.ReasonTimedOut {
		t.Errorf("task = %+v, want it failed as timed out", got.Status.Tasks[0])
	}
}

// TestDisabledNative shows a Workflow with the tinkerbell.org/disabled annotation lists its tasks, so
// the Agents it waits for are known, and starts nothing.
func TestDisabledNative(t *testing.T) {
	wf := nativeWorkflow()
	wf.Annotations = map[string]string{engine.AnnotationDisabled: "maintenance"}
	h := newHarness(t, wf, nativeReferences(), append(nativeTasks(), nativeHardware())...)
	h.reconcile()
	got := h.get()
	if len(got.Status.Tasks) != 2 || got.Status.Tasks[0].AgentID != "agent-hw" || got.Status.Tasks[1].AgentID != "agent-2" {
		t.Fatalf("tasks = %+v, want both listed with their Agents", got.Status.Tasks)
	}
	for _, tk := range got.Status.Tasks {
		if tk.State != v1alpha2.WorkflowTaskStatePending || len(tk.Actions) != 0 {
			t.Errorf("task %s = %s with %d actions, want it pending and unrendered", tk.Name, tk.State, len(tk.Actions))
		}
	}
	if c := condition(got, v1alpha2.WorkflowConditionDisabled); c == nil || c.Status != metav1.ConditionTrue || c.Reason != v1alpha2.ReasonDisabled || c.Message != "maintenance" {
		t.Errorf("Disabled = %+v, want True/%s with the annotation's reason", c, v1alpha2.ReasonDisabled)
	}
	if engine.Started(got) {
		t.Error("a disabled Workflow does not start")
	}
}

// TestGlobalTimeoutFirstActionSkipped verifies the Workflow's timeout counts from the start of the
// Workflow, the first boot operation or Agent pickup, and a first task that runs nothing does not start it.
func TestGlobalTimeoutFirstActionSkipped(t *testing.T) {
	wf := nativeWorkflow()
	// task-b, which renders to nothing, goes first.
	wf.Spec.Tasks[0], wf.Spec.Tasks[1] = wf.Spec.Tasks[1], wf.Spec.Tasks[0]
	h := newHarness(t, wf, nativeReferences(), append(nativeTasks(), nativeHardware())...)
	h.reconcile()
	got := h.get()
	if got.Status.Tasks[0].State != v1alpha2.WorkflowTaskStateSucceeded || engine.Started(got) {
		t.Fatalf("first task %s, started %v; want it skipped and the Workflow not started", got.Status.Tasks[0].State, engine.Started(got))
	}
	h.agent(func(wf *v1alpha2.Workflow) { engine.Start(wf, metav1.NewTime(h.now)) })
	if got := h.get(); got.Status.StartTime == nil || !got.Status.StartTime.Time.Equal(h.now) {
		t.Fatalf("startTime = %v, want it set when the Agent picked up the first task that runs", got.Status.StartTime)
	}
	// 600s from then.
	h.now = h.now.Add(599 * time.Second)
	if h.reconcile(); engine.Finished(h.get()) {
		t.Fatal("timed out early")
	}
	h.now = h.now.Add(2 * time.Second)
	h.reconcile()
	if c := condition(h.get(), v1alpha2.WorkflowConditionSucceeded); c == nil || c.Reason != v1alpha2.ReasonTimedOut {
		t.Fatalf("Succeeded = %+v, want timed out", c)
	}
}

// TestEFIBoot shows the Jobs boot Hardware with the mode its platform says, spelled out on every boot
// device operation, whatever way the BMC is reached.
func TestEFIBoot(t *testing.T) {
	withPlatform := func(f v1alpha2.FirmwareInterface) *v1alpha2.Hardware {
		hw := nativeHardware()
		if f != "" {
			hw.Spec.Platform = &v1alpha2.Platform{Firmware: f}
		}
		return hw
	}
	tests := map[string]struct {
		hw   *v1alpha2.Hardware
		want bmc.BootDeviceMode
	}{
		"UEFI firmware":     {hw: withPlatform(v1alpha2.FirmwareInterfaceUEFI), want: bmc.BootDeviceModeUEFI},
		"BIOS firmware":     {hw: withPlatform(v1alpha2.FirmwareInterfaceBIOS), want: bmc.BootDeviceModeBIOS},
		"firmware not said": {hw: withPlatform(""), want: bmc.BootDeviceModeUEFI},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			wf := nativeWorkflow()
			wf.Spec.Tasks[0].Boot = &v1alpha2.Boot{Method: v1alpha2.BootMethodNetboot}
			h := newHarness(t, wf, nativeReferences(), append(nativeTasks(), tt.hw)...)
			for range 4 {
				h.reconcile()
			}
			job := &bmc.Job{}
			if err := h.c.Get(context.Background(), client.ObjectKey{Name: "netboot-wf", Namespace: "default"}, job); err != nil {
				t.Fatal(err)
			}
			var modes []bmc.BootDeviceMode
			for _, op := range job.Spec.Operations {
				if op.BootDevice != nil {
					modes = append(modes, op.BootDevice.Mode)
				}
			}
			if d := cmp.Diff([]bmc.BootDeviceMode{tt.want}, modes); d != "" {
				t.Errorf("boot device modes (-want +got):\n%s", d)
			}
		})
	}
}
