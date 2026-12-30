package tinkerbell

import (
	"slices"
	"testing"
	"time"

	"github.com/tinkerbell/tinkerbell/api/internal/convert"

	"github.com/google/go-cmp/cmp"
	bmcv1 "github.com/tinkerbell/tinkerbell/api/v1alpha1/bmc"
	v1alpha2 "github.com/tinkerbell/tinkerbell/api/v1alpha2/tinkerbell"
	bmcv2 "github.com/tinkerbell/tinkerbell/api/v1alpha2/tinkerbell/bmc"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/randfill"
)

func v1Workflow() *Workflow {
	start := metav1.Unix(1000, 0)
	return &Workflow{
		TypeMeta:   metav1.TypeMeta{APIVersion: "tinkerbell.org/v1alpha1", Kind: "Workflow"},
		ObjectMeta: metav1.ObjectMeta{Name: "wf1", Namespace: "tink"},
		Spec: WorkflowSpec{
			TemplateRef: "tpl1",
			HardwareRef: "hw1",
			HardwareMap: map[string]string{"device_1": "52:54:00:00:00:01"},
			BootOptions: BootOptions{
				ToggleAllowNetboot: true,
				BootMode:           BootModeISO, // deprecated alias of isoboot
				ISOURL:             "http://iso.example.com/hook.iso",
				CustombootConfig: CustombootConfig{
					PreparingActions: []bmcv1.Action{{OneTimeBootDeviceAction: &bmcv1.OneTimeBootDeviceAction{Devices: []bmcv1.BootDevice{"pxe"}, EFIBoot: true}}},
					PostActions:      []bmcv1.Action{{PowerAction: convert.Ptr(bmcv1.PowerHardOff)}},
				},
			},
		},
		Status: WorkflowStatus{
			AgentID: "52:54:00:00:00:01",
			State:   WorkflowStateRunning,
			BootOptions: BootOptionsStatus{
				AllowNetboot: AllowNetbootStatus{ToggledTrue: true},
				Jobs:         map[string]JobStatus{"netboot": {UID: "u1", Complete: true}},
			},
			TemplateRendering:   TemplateRenderingSuccessful,
			GlobalTimeout:       1800,
			GlobalExecutionStop: &start,
			CurrentState: &CurrentState{
				AgentID: "52:54:00:00:00:01", TaskID: "t1", TaskName: "install", ActionID: "a2", ActionName: "write", State: WorkflowStateRunning,
			},
			Tasks: []Task{{
				ID: "t1", Name: "install", AgentID: "52:54:00:00:00:01",
				Volumes: []string{"/dev:/dev"}, Environment: map[string]string{"A": "1"},
				Actions: []Action{
					{
						ID: "a1", Name: "stream", Image: "quay.io/x/image2disk", Timeout: 600, Command: []string{"sh", "-c", "true"},
						Namespaces: &ActionNamespaces{PID: "host"}, State: WorkflowStateSuccess,
						ExecutionStart: &start, ExecutionStop: &start, ExecutionDuration: "1s", Message: "done",
					},
					{ID: "a2", Name: "write", Image: "quay.io/x/writefile", State: WorkflowStateRunning},
				},
			}},
			Conditions: []WorkflowCondition{{Type: TemplateRenderedSuccess, Status: metav1.ConditionTrue, Reason: "Complete", Time: &start}},
		},
	}
}

func wfToV2(t *testing.T, in *Workflow) *v1alpha2.Workflow {
	t.Helper()
	out := &v1alpha2.Workflow{}
	if err := apiRoundTrip(t, in).ConvertTo(out); err != nil {
		t.Fatal(err)
	}
	return apiRoundTrip(t, out)
}

func wfToV1(t *testing.T, in *v1alpha2.Workflow) *Workflow {
	t.Helper()
	out := &Workflow{}
	if err := out.ConvertFrom(apiRoundTrip(t, in)); err != nil {
		t.Fatal(err)
	}
	return apiRoundTrip(t, out)
}

func TestWorkflowToV1Alpha2Mapping(t *testing.T) {
	got := wfToV2(t, v1Workflow())
	if got.Annotations[AnnotationTemplate] != "tpl1" {
		t.Errorf("template annotation: %v", got.Annotations)
	}
	if got.Spec.Vars["device_1"] != "52:54:00:00:00:01" {
		t.Errorf("hardwareMap -> vars: %+v", got.Spec.Vars)
	}
	if len(got.Spec.Tasks) != 1 || got.Spec.Tasks[0].Target.HardwareRef.Name != "hw1" || got.Spec.Tasks[0].Name != "template" || got.Spec.Tasks[0].RenderPolicy != v1alpha2.RenderPolicyOnCreate {
		t.Fatalf("hardware binding: %+v", got.Spec.Tasks)
	}
	bo := got.Spec.Tasks[0].Boot
	if bo.Method != v1alpha2.BootMethodISOBoot || bo.NetbootPolicy != v1alpha2.NetbootPolicyEnabledDuringTask || bo.ISOBoot.URL != "http://iso.example.com/hook.iso" {
		t.Errorf("boot options: %+v", bo)
	}

	// Boot options without any: the marker that lets a task have no taskRef.
	plain := v1Workflow()
	plain.Spec.BootOptions = BootOptions{}
	if b := wfToV2(t, plain).Spec.Tasks[0].Boot; b == nil || !convert.IsNoopBoot(*b) || b.NetbootPolicy != v1alpha2.NetbootPolicyUnchanged {
		t.Errorf("no boot options: boot = %+v, want netbootPolicy Unchanged", b)
	}
	// No Hardware: no task, because a v1alpha2 task needs one to boot; the options stay in the stash.
	none := v1Workflow()
	none.Spec.HardwareRef = ""
	if tasks := wfToV2(t, none).Spec.Tasks; len(tasks) != 0 {
		t.Errorf("tasks without a hardwareRef: %+v", tasks)
	}
	// customboot keeps its operations.
	custom := v1Workflow()
	custom.Spec.BootOptions.BootMode = BootModeCustomboot
	cb := wfToV2(t, custom).Spec.Tasks[0].Boot.CustomBoot
	if cb == nil || cb.PreOperations[0].BootDevice.Name != bmcv2.BootDevicePXE || cb.PreOperations[0].BootDevice.Override != "" || cb.PreOperations[0].BootDevice.Mode != bmcv2.BootDeviceModeUEFI || *cb.PostOperations[0].Power != bmcv2.PowerOperationOff {
		t.Errorf("customboot: %+v", cb)
	}

	st := got.Status
	if len(st.Tasks) != 1 || st.Tasks[0].State != v1alpha2.WorkflowTaskStateRunning || st.Tasks[0].ID != "t1" || st.Tasks[0].AgentID != "52:54:00:00:00:01" {
		t.Fatalf("tasks: %+v", st.Tasks)
	}
	if a := st.Tasks[0].Actions[1]; a.ID != "a2" || a.State != v1alpha2.ActionStateRunning || a.Name != "write" {
		t.Errorf("current action: %+v", a)
	}
	a := st.Tasks[0].Actions[0]
	if a.Command != "sh" || len(a.Args) != 2 || a.Namespaces.PID != "host" || convert.Deref(a.TimeoutSeconds) != 600 || a.Message != "done" || a.State != v1alpha2.ActionStateSucceeded {
		t.Errorf("action: %+v", a)
	}
	if a.Env["A"] != "1" || !slices.Equal(a.Volumes, []v1alpha2.Volume{"/dev:/dev"}) {
		t.Errorf("the task's environment and volumes are merged into its actions: %+v %+v", a.Env, a.Volumes)
	}
	if want := time.Unix(1000-1800, 0); !st.StartTime.Time.Equal(want) {
		t.Errorf("startTime = %v, want the global stop less the timeout, %v", st.StartTime, want)
	}
	if b := st.Tasks[0].Boot; b == nil || b.NetbootEnabledTime == nil || b.NetbootDisabledTime != nil || !b.Jobs["netboot"].Complete || b.Jobs["netboot"].UID != "u1" {
		t.Errorf("boot status: %+v", b)
	}
	var succeeded, rendered *metav1.Condition
	for i, c := range st.Conditions {
		switch c.Type {
		case v1alpha2.WorkflowConditionSucceeded:
			succeeded = &st.Conditions[i]
		case v1alpha2.TemplateRenderedSuccess:
			rendered = &st.Conditions[i]
		}
	}
	if succeeded == nil || succeeded.Status != metav1.ConditionUnknown || succeeded.Reason != v1alpha2.ReasonRunning || rendered == nil || rendered.Status != metav1.ConditionTrue {
		t.Errorf("conditions: %+v", st.Conditions)
	}
}

// StateToV1Alpha1 and StateToV1Alpha2 are inverse for the states v1alpha1 has.
func TestStateConversion(t *testing.T) {
	for v1, v2 := range map[WorkflowState]v1alpha2.WorkflowTaskState{
		WorkflowStatePreparing: v1alpha2.WorkflowTaskStatePreparing,
		WorkflowStatePending:   v1alpha2.WorkflowTaskStateWaitingForAgent,
		WorkflowStateRunning:   v1alpha2.WorkflowTaskStateRunning,
		WorkflowStatePost:      v1alpha2.WorkflowTaskStateFinishing,
		WorkflowStateSuccess:   v1alpha2.WorkflowTaskStateSucceeded,
		WorkflowStateFailed:    v1alpha2.WorkflowTaskStateFailed,
	} {
		if got := StateToV1Alpha2(v1); got != v2 {
			t.Errorf("StateToV1Alpha2(%s) = %s, want %s", v1, got, v2)
		}
		if got := StateToV1Alpha1(v2); got != v1 {
			t.Errorf("StateToV1Alpha1(%s) = %s, want %s", v2, got, v1)
		}
	}
	if got := StateToV1Alpha2("STATE_PENDING"); got != v1alpha2.WorkflowTaskStateWaitingForAgent {
		t.Errorf("the deprecated STATE_PENDING = %s", got)
	}
	if got := StateToV1Alpha2(WorkflowStateTimeout); got != v1alpha2.WorkflowTaskStateFailed {
		t.Errorf("a timeout is a failed task, got %s", got)
	}
	if got := StateToV1Alpha1(v1alpha2.WorkflowTaskStatePending); got != "" {
		t.Errorf("a task that has not started has no v1alpha1 state, got %q", got)
	}
}

func TestWorkflowRoundTripFromV1Alpha1(t *testing.T) {
	orig := v1Workflow()
	back := wfToV1(t, wfToV2(t, orig))
	delete(back.Annotations, convert.AnnotationV1Alpha2)
	if d := cmp.Diff(apiRoundTrip(t, orig), back, cmpOpts...); d != "" {
		t.Errorf("round trip changed the Workflow (-want +got):\n%s", d)
	}
}

// A v1alpha1 status that went through v1alpha2 comes back as it was while the v1alpha2 status is
// unchanged. Once it changes, the v1alpha1 status is derived from it again (the derivation does not
// need the stash).
func TestWorkflowStatusRoundTrip(t *testing.T) {
	orig := v1Workflow()
	hub := wfToV2(t, orig)
	back := wfToV1(t, hub)
	if d := cmp.Diff(apiRoundTrip(t, orig).Status, back.Status, cmpOpts...); d != "" {
		t.Errorf("status round trip (-want +got):\n%s", d)
	}

	hub.Status.Tasks[0].Actions[1].State = v1alpha2.ActionStateSucceeded
	hub.Status.Tasks[0].State = v1alpha2.WorkflowTaskStateSucceeded
	for i, c := range hub.Status.Conditions {
		if c.Type == v1alpha2.WorkflowConditionSucceeded {
			hub.Status.Conditions[i] = metav1.Condition{
				Type: v1alpha2.WorkflowConditionSucceeded, Status: metav1.ConditionTrue, Reason: v1alpha2.ReasonSucceeded, LastTransitionTime: metav1.Unix(2000, 0),
			}
		}
	}
	st := wfToV1(t, hub).Status
	if st.State != WorkflowStateSuccess || st.Tasks[0].Actions[1].State != WorkflowStateSuccess || st.TemplateRendering != TemplateRenderingSuccessful {
		t.Errorf("derived status: state %s, task %+v, rendering %s", st.State, st.Tasks[0], st.TemplateRendering)
	}
}

// The v1alpha1 status of a v1alpha2 Workflow that never saw v1alpha1: its state, current state, boot
// options and global timeout come from the tasks, the Succeeded condition and the spec.
func TestWorkflowStatusToV1Alpha1(t *testing.T) {
	start := metav1.Unix(1000, 0)
	wf := &v1alpha2.Workflow{
		TypeMeta:   metav1.TypeMeta{APIVersion: "tinkerbell.org/v1alpha2", Kind: "Workflow"},
		ObjectMeta: metav1.ObjectMeta{Name: "wf", Namespace: "tink", Annotations: map[string]string{annotationDisabled: "paused"}},
		Spec:       v1alpha2.WorkflowSpec{TimeoutSeconds: convert.Ptr[int64](600)},
		Status: v1alpha2.WorkflowStatus{
			StartTime: &start,
			Tasks: []v1alpha2.WorkflowTaskStatus{
				{Name: "a", ID: "t1", AgentID: "ag", State: v1alpha2.WorkflowTaskStateSucceeded, Boot: &v1alpha2.BootStatus{NetbootEnabledTime: &start, NetbootDisabledTime: &start}},
				{Name: "b", ID: "t2", AgentID: "ag2", State: v1alpha2.WorkflowTaskStateRunning, Actions: []v1alpha2.ActionStatus{
					{Action: v1alpha2.Action{Name: "x", Image: "i"}, ID: "a1", State: v1alpha2.ActionStateSucceeded},
					{Action: v1alpha2.Action{Name: "y", Image: "i"}, ID: "a2", State: v1alpha2.ActionStateRunning},
				}},
			},
			Conditions: []metav1.Condition{{Type: v1alpha2.WorkflowConditionSucceeded, Status: metav1.ConditionUnknown, Reason: v1alpha2.ReasonRunning, LastTransitionTime: start}},
		},
	}
	got := wfToV1(t, wf)
	st := got.Status
	if st.State != WorkflowStateRunning || st.AgentID != "ag2" || st.GlobalTimeout != 600 || st.GlobalExecutionStop == nil || st.GlobalExecutionStop.Unix() != 1600 {
		t.Errorf("status: %+v", st)
	}
	if c := st.CurrentState; c == nil || c.TaskID != "t2" || c.ActionID != "a2" || c.ActionName != "y" || c.State != WorkflowStateRunning {
		t.Errorf("current state: %+v", c)
	}
	if !st.BootOptions.AllowNetboot.ToggledTrue || !st.BootOptions.AllowNetboot.ToggledFalse {
		t.Errorf("boot options: %+v", st.BootOptions)
	}
	if !convert.Deref(got.Spec.Disabled) {
		t.Errorf("the disabled annotation is spec.disabled in v1alpha1: %+v", got.Spec)
	}

	wf.Status.Conditions[0] = metav1.Condition{Type: v1alpha2.WorkflowConditionSucceeded, Status: metav1.ConditionFalse, Reason: v1alpha2.ReasonTimedOut, LastTransitionTime: start}
	wf.Status.Tasks[1].State = v1alpha2.WorkflowTaskStateFailed
	if got := wfToV1(t, wf).Status.State; got != WorkflowStateTimeout {
		t.Errorf("a timed out Workflow is %s, want TIMEOUT", got)
	}
}

func TestWorkflowRoundTripFromV1Alpha2(t *testing.T) {
	hw := v1alpha2.WorkflowTaskTarget{HardwareRef: &v1alpha2.SimpleReference{Name: "hw2"}}
	orig := &v1alpha2.Workflow{
		TypeMeta:   metav1.TypeMeta{APIVersion: "tinkerbell.org/v1alpha2", Kind: "Workflow"},
		ObjectMeta: metav1.ObjectMeta{Name: "wf2", Namespace: "tink"},
		Spec: v1alpha2.WorkflowSpec{
			TaskInputs:     v1alpha2.TaskInputs{Env: map[string]string{"X": "1"}, Vars: map[string]string{"role": "cp"}},
			TimeoutSeconds: convert.Ptr[int64](3600),
			Tasks: []v1alpha2.WorkflowTask{
				{
					Name: "install", Target: hw, RenderPolicy: v1alpha2.RenderPolicyOnCreate, TaskRef: &v1alpha2.SimpleReference{Name: "install"},
					Boot: &v1alpha2.Boot{Method: v1alpha2.BootMethodCustomBoot, CustomBoot: &v1alpha2.CustomBoot{
						PreOperations: []bmcv2.Operation{{Power: convert.Ptr(bmcv2.PowerOperationPowerCycle), TimeoutSeconds: convert.Ptr[int64](30)}},
					}},
				},
				{Name: "reboot", Target: hw, RenderPolicy: v1alpha2.RenderPolicyOnCreate, TaskRef: &v1alpha2.SimpleReference{Name: "reboot"}},
			},
		},
	}
	spoke := wfToV1(t, orig)
	if spoke.Spec.HardwareRef != "hw2" || spoke.Spec.TemplateRef != "" || spoke.Spec.BootOptions.BootMode != "customboot" || spoke.Spec.HardwareMap["role"] != "cp" {
		t.Errorf("v1alpha1 view: %+v", spoke.Spec)
	}
	back := wfToV2(t, spoke)
	delete(back.Annotations, convert.AnnotationV1Alpha1)
	if d := cmp.Diff(apiRoundTrip(t, orig), back, cmpOpts...); d != "" {
		t.Errorf("round trip changed the Workflow (-want +got):\n%s", d)
	}

	// A v1alpha1 client disables it: the v1alpha2 tasks survive, and the annotation disables it.
	spoke.Spec.Disabled = convert.Ptr(true)
	changed := wfToV2(t, spoke)
	if len(changed.Spec.Tasks) != 2 || changed.Spec.Tasks[0].TaskRef.Name != "install" || changed.Annotations[annotationDisabled] == "" || changed.Spec.Env["X"] != "1" {
		t.Errorf("v1alpha2 spec lost after a v1alpha1 change: %+v %v", changed.Spec, changed.Annotations)
	}
	if d := cmp.Diff(orig.Spec.Tasks[0].Boot, changed.Spec.Tasks[0].Boot, cmpOpts...); d != "" {
		t.Errorf("boot options v1alpha1 shows unchanged must stay as they were, with the timeout v1alpha1 has no place for (-want +got):\n%s", d)
	}
	// And enables it again.
	spoke = wfToV1(t, changed)
	spoke.Spec.Disabled = nil
	if _, ok := wfToV2(t, spoke).Annotations[annotationDisabled]; ok {
		t.Error("a v1alpha1 client that clears disabled must remove the annotation")
	}
}

func TestWorkflowRestoreAfterV1Alpha2Change(t *testing.T) {
	hub := wfToV2(t, v1Workflow())
	hub.Annotations[annotationDisabled] = "paused"
	got := wfToV1(t, hub)
	want := v1Workflow().Spec
	want.Disabled = convert.Ptr(true)
	if d := cmp.Diff(want, got.Spec, cmpOpts...); d != "" {
		t.Errorf("v1alpha1 spec after a v1alpha2 change (-want +got):\n%s", d)
	}
}

func TestJobRoundTrips(t *testing.T) {
	v1 := &bmcv1.Job{
		TypeMeta:   metav1.TypeMeta{APIVersion: "bmc.tinkerbell.org/v1alpha1", Kind: "Job"},
		ObjectMeta: metav1.ObjectMeta{Name: "j1", Namespace: "tink"},
		Spec: bmcv1.JobSpec{
			MachineRef: bmcv1.MachineRef{Name: "m1", Namespace: "tink"},
			Tasks: []bmcv1.Action{
				{PowerAction: convert.Ptr(bmcv1.PowerHardOff), BootDevice: &bmcv1.BootDeviceConfig{Device: "pxe", EFIBoot: true}},
				{VirtualMediaAction: &bmcv1.VirtualMediaAction{MediaURL: "http://x/y.iso", Kind: "CD"}},
				{NetworkBootConfig: &bmcv1.NetworkBootConfig{HTTPBootEnabled: convert.Ptr(true)}},
			},
		},
		Status: bmcv1.JobStatus{Conditions: []bmcv1.JobCondition{{Type: bmcv1.JobCompleted, Status: bmcv1.ConditionTrue}}},
	}
	hub := &bmcv2.Job{}
	if err := apiRoundTrip(t, v1).ConvertTo(hub); err != nil {
		t.Fatal(err)
	}
	if hub.Annotations[bmcv1.AnnotationMachine] != "tink/m1" || len(hub.Spec.Operations) != 4 || hub.Spec.Operations[1].BootDevice.Name != bmcv2.BootDevicePXE {
		t.Errorf("v1alpha2 Job: %+v %+v", hub.Annotations, hub.Spec.Operations)
	}
	back := &bmcv1.Job{}
	if err := back.ConvertFrom(apiRoundTrip(t, hub)); err != nil {
		t.Fatal(err)
	}
	delete(back.Annotations, convert.AnnotationV1Alpha2)
	if d := cmp.Diff(apiRoundTrip(t, v1), apiRoundTrip(t, back), cmpOpts...); d != "" {
		t.Errorf("v1alpha1 Job round trip (-want +got):\n%s", d)
	}

	v2 := &bmcv2.Job{
		TypeMeta:   metav1.TypeMeta{APIVersion: "bmc.tinkerbell.org/v1alpha2", Kind: "Job"},
		ObjectMeta: metav1.ObjectMeta{Name: "j2", Namespace: "tink"},
		Spec: bmcv2.JobSpec{
			HardwareRef: &bmcv2.SimpleReference{Name: "hw2"},
			Operations:  []bmcv2.Operation{{Power: convert.Ptr(bmcv2.PowerOperationOn), TimeoutSeconds: convert.Ptr[int64](60)}},
		},
		Status: bmcv2.JobStatus{CompletedOperations: 1},
	}
	spoke := &bmcv1.Job{}
	if err := spoke.ConvertFrom(apiRoundTrip(t, v2)); err != nil {
		t.Fatal(err)
	}
	again := &bmcv2.Job{}
	if err := apiRoundTrip(t, spoke).ConvertTo(again); err != nil {
		t.Fatal(err)
	}
	delete(again.Annotations, convert.AnnotationV1Alpha1)
	want := apiRoundTrip(t, v2)
	want.Status.CompletedOperations = 0 // status v1alpha1 has no place for; only Rufio writes it, in v1alpha2
	if d := cmp.Diff(want, apiRoundTrip(t, again), cmpOpts...); d != "" {
		t.Errorf("v1alpha2 Job round trip (-want +got):\n%s", d)
	}
}

func TestWorkflowAndJobRoundTripFuzz(t *testing.T) {
	f := randfill.New().NilChance(0.3).NumElements(0, 3).Funcs(
		func(tm *metav1.Time, c randfill.Continue) { *tm = metav1.Unix(c.Int63n(1<<31), 0) },
	)
	for range 300 {
		wf := &Workflow{TypeMeta: metav1.TypeMeta{APIVersion: "tinkerbell.org/v1alpha1", Kind: "Workflow"}, ObjectMeta: metav1.ObjectMeta{Name: "x", Namespace: "n"}}
		f.Fill(&wf.Spec)
		wf = apiRoundTrip(t, wf)
		back := wfToV1(t, wfToV2(t, wf))
		delete(back.Annotations, convert.AnnotationV1Alpha2)
		if d := cmp.Diff(wf, back, cmpOpts...); d != "" {
			t.Fatalf("Workflow round trip (-want +got):\n%s", d)
		}

		j := &bmcv1.Job{TypeMeta: metav1.TypeMeta{APIVersion: "bmc.tinkerbell.org/v1alpha1", Kind: "Job"}, ObjectMeta: metav1.ObjectMeta{Name: "x"}}
		f.Fill(&j.Spec)
		j = apiRoundTrip(t, j)
		hub := &bmcv2.Job{}
		if err := j.DeepCopy().ConvertTo(hub); err != nil {
			t.Fatal(err)
		}
		jb := &bmcv1.Job{}
		if err := jb.ConvertFrom(apiRoundTrip(t, hub)); err != nil {
			t.Fatal(err)
		}
		delete(jb.Annotations, convert.AnnotationV1Alpha2)
		if d := cmp.Diff(j, apiRoundTrip(t, jb), cmpOpts...); d != "" {
			t.Fatalf("Job round trip (-want +got):\n%s", d)
		}
	}
}
