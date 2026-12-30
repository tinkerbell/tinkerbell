package engine

import (
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	"github.com/tinkerbell/tinkerbell/api/conversion"
	v1alpha2 "github.com/tinkerbell/tinkerbell/api/v1alpha2/tinkerbell"
	"github.com/tinkerbell/tinkerbell/api/v1alpha2/tinkerbell/bmc"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
)

var now = metav1.NewTime(time.Date(2026, 12, 8, 10, 0, 0, 0, time.UTC))

const (
	pending   = v1alpha2.WorkflowTaskStatePending
	preparing = v1alpha2.WorkflowTaskStatePreparing
	waiting   = v1alpha2.WorkflowTaskStateWaitingForAgent
	running   = v1alpha2.WorkflowTaskStateRunning
	finishing = v1alpha2.WorkflowTaskStateFinishing
	succeeded = v1alpha2.WorkflowTaskStateSucceeded
	failed    = v1alpha2.WorkflowTaskStateFailed

	aPending   = v1alpha2.ActionStatePending
	aRunning   = v1alpha2.ActionStateRunning
	aSucceeded = v1alpha2.ActionStateSucceeded
)

// st is a status task in state with actions in the given states.
func st(name string, state v1alpha2.WorkflowTaskState, actions ...v1alpha2.ActionState) v1alpha2.WorkflowTaskStatus {
	t := v1alpha2.WorkflowTaskStatus{Name: name, ID: types.UID("id-" + name), State: state}
	for i, a := range actions {
		t.Actions = append(t.Actions, v1alpha2.ActionStatus{Action: v1alpha2.Action{Name: string(rune('a' + i))}, State: a})
	}
	return t
}

var (
	hw      = &v1alpha2.SimpleReference{Name: "hw"}
	taskRef = &v1alpha2.SimpleReference{Name: "task"}
	toggle  = &v1alpha2.Boot{NetbootPolicy: v1alpha2.NetbootPolicyEnabledDuringTask}
	netboot = &v1alpha2.Boot{Method: v1alpha2.BootMethodNetboot}
	isoboot = &v1alpha2.Boot{Method: v1alpha2.BootMethodISOBoot, ISOBoot: &v1alpha2.ISOBoot{URL: "http://example.com/x.iso"}}
)

// spec is a Workflow Task named name on hw, with a Task unless boot only.
func spec(name string, boot *v1alpha2.Boot, ref *v1alpha2.SimpleReference) v1alpha2.WorkflowTask {
	return v1alpha2.WorkflowTask{
		Name:    name,
		Target:  v1alpha2.WorkflowTaskTarget{HardwareRef: hw},
		TaskRef: ref,
		Boot:    boot,
	}
}

func workflow(specs []v1alpha2.WorkflowTask, tasks ...v1alpha2.WorkflowTaskStatus) *v1alpha2.Workflow {
	return &v1alpha2.Workflow{
		ObjectMeta: metav1.ObjectMeta{Name: "wf", Namespace: "ns"},
		Spec:       v1alpha2.WorkflowSpec{Tasks: specs},
		Status:     v1alpha2.WorkflowStatus{Tasks: tasks},
	}
}

func compatWorkflow(boot *v1alpha2.Boot, tasks ...v1alpha2.WorkflowTaskStatus) *v1alpha2.Workflow {
	wf := workflow([]v1alpha2.WorkflowTask{spec("template", boot, nil)}, tasks...)
	wf.Annotations = map[string]string{conversion.AnnotationTemplate: "tpl"}
	return wf
}

func TestCompat(t *testing.T) {
	wf := compatWorkflow(nil)
	if !Compat(wf) {
		t.Error("a Workflow created through v1alpha1 without Task references runs in compatibility mode")
	}
	wf.Spec.Tasks[0].TaskRef = taskRef
	if Compat(wf) {
		t.Error("a Workflow referencing Tasks is native")
	}
	if Compat(&v1alpha2.Workflow{}) {
		t.Error("a Workflow without a Template is native")
	}
}

func TestCurrentDerivedFromStatus(t *testing.T) {
	tests := map[string]struct {
		tasks      []v1alpha2.WorkflowTaskStatus
		wantTask   int
		wantAction int
		wantOK     bool
	}{
		"nothing is rendered": {tasks: nil, wantTask: -1, wantAction: -1},
		"no task finished": {
			tasks:    []v1alpha2.WorkflowTaskStatus{st("a", running, aRunning, aPending), st("b", pending, aPending)},
			wantTask: 0, wantAction: 0, wantOK: true,
		},
		"one task finished": {
			tasks: []v1alpha2.WorkflowTaskStatus{
				st("a", succeeded, aSucceeded), st("b", running, aSucceeded, aRunning, aPending), st("c", pending, aPending),
			},
			wantTask: 1, wantAction: 1, wantOK: true,
		},
		"two tasks finished": {
			tasks: []v1alpha2.WorkflowTaskStatus{
				st("a", succeeded, aSucceeded), st("b", succeeded, aSucceeded, aSucceeded), st("c", waiting, aPending),
			},
			wantTask: 2, wantAction: 0, wantOK: true,
		},
		"every action done but the task is Finishing": {
			tasks:    []v1alpha2.WorkflowTaskStatus{st("a", finishing, aSucceeded)},
			wantTask: 0, wantAction: -1, wantOK: true,
		},
		"a task not rendered yet has no action": {
			tasks:    []v1alpha2.WorkflowTaskStatus{st("a", succeeded, aSucceeded), st("b", pending)},
			wantTask: 1, wantAction: -1, wantOK: true,
		},
		"all finished": {
			tasks:    []v1alpha2.WorkflowTaskStatus{st("a", succeeded, aSucceeded), st("b", succeeded)},
			wantTask: -1, wantAction: -1,
		},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			task, action, ok := Current(workflow(nil, tt.tasks...))
			if task != tt.wantTask || action != tt.wantAction || ok != tt.wantOK {
				t.Errorf("Current() = %d, %d, %v; want %d, %d, %v", task, action, ok, tt.wantTask, tt.wantAction, tt.wantOK)
			}
		})
	}
}

func TestBootCompat(t *testing.T) {
	// v1alpha1 boot options apply before the first and after the last task that runs anything.
	wf := compatWorkflow(toggle,
		st("0", succeeded), st("1", pending, aPending), st("2", pending, aPending), st("3", succeeded))
	for j, want := range []bool{false, true, false, false} {
		if got := BootBefore(wf, j) != nil; got != want {
			t.Errorf("BootBefore(%d) = %v, want %v", j, got, want)
		}
	}
	for j, want := range []bool{false, false, true, false} {
		if got := BootAfter(wf, j) != nil; got != want {
			t.Errorf("BootAfter(%d) = %v, want %v", j, got, want)
		}
	}
	b := BootBefore(wf, 1)
	if b.Index != 0 || b.Hardware != "hw" || !NetbootEnabledDuringTask(b.Task) {
		t.Errorf("boot = %+v", b)
	}
	// Every task runs against the Workflow's Hardware, and its boot state is on the first.
	if ref := HardwareRef(wf, 2); ref == nil || ref.Name != "hw" {
		t.Errorf("HardwareRef(2) = %+v", ref)
	}
	if BootHolder(wf, 2) != 0 {
		t.Errorf("BootHolder(2) = %d, want the first task", BootHolder(wf, 2))
	}
}

func TestBootNative(t *testing.T) {
	wf := workflow([]v1alpha2.WorkflowTask{
		{Name: "t0", Target: v1alpha2.WorkflowTaskTarget{AgentID: "agent"}, TaskRef: taskRef},
		spec("t1", netboot, taskRef),
		spec("t2", nil, taskRef),
	}, st("t0", pending, aPending), st("t1", pending, aPending), st("t2", pending, aPending))
	if BootBefore(wf, 0) != nil || BootAfter(wf, 0) != nil || HardwareRef(wf, 0) != nil {
		t.Error("task 0 has no Hardware")
	}
	if b := BootBefore(wf, 1); b == nil || b.Index != 1 || b.Hardware != "hw" {
		t.Errorf("BootBefore(1) = %+v", b)
	}
	if !BootBefore(wf, 1).Pre() || BootAfter(wf, 1).Post() {
		t.Error("netboot boots before its task and leaves nothing to undo after it")
	}
	if BootBefore(wf, 2) != nil {
		t.Error("task 2 has Hardware but no boot options")
	}
	if BootHolder(wf, 2) != 2 {
		t.Error("a native task holds its own boot state")
	}
	if SpecIndex(wf, 1) != 1 || SpecIndex(wf, 3) != -1 {
		t.Error("SpecIndex")
	}
}

func TestPrePost(t *testing.T) {
	custom := func(pre, post int) *v1alpha2.Boot {
		return &v1alpha2.Boot{Method: v1alpha2.BootMethodCustomBoot, CustomBoot: &v1alpha2.CustomBoot{
			PreOperations: make([]bmc.Operation, pre), PostOperations: make([]bmc.Operation, post),
		}}
	}
	tests := map[string]struct {
		boot      *v1alpha2.Boot
		pre, post bool
	}{
		"toggle":                   {boot: toggle, pre: true, post: true},
		"unchanged":                {boot: &v1alpha2.Boot{NetbootPolicy: v1alpha2.NetbootPolicyUnchanged}},
		"netboot":                  {boot: netboot, pre: true},
		"isoboot":                  {boot: isoboot, pre: true, post: true},
		"customboot without ops":   {boot: custom(0, 0)},
		"customboot with pre ops":  {boot: custom(1, 0), pre: true},
		"customboot with post ops": {boot: custom(0, 1), post: true},
		"customboot with both":     {boot: custom(2, 2), pre: true, post: true},
		"netboot with toggle":      {boot: &v1alpha2.Boot{Method: v1alpha2.BootMethodNetboot, NetbootPolicy: v1alpha2.NetbootPolicyEnabledDuringTask}, pre: true, post: true},
		"no boot options at all":   {boot: nil},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			b := &Boot{Task: spec("t", tt.boot, taskRef)}
			if b.Pre() != tt.pre || b.Post() != tt.post {
				t.Errorf("Pre, Post = %v, %v; want %v, %v", b.Pre(), b.Post(), tt.pre, tt.post)
			}
		})
	}
	var none *Boot
	if none.Pre() || none.Post() {
		t.Error("no boot options have no work")
	}
}

func op(t *testing.T, o bmc.Operation) string {
	t.Helper()
	switch {
	case o.Power != nil:
		return "power " + o.Power.String()
	case o.BootDevice != nil:
		return "bootDevice " + o.BootDevice.Name.String() + " " + string(o.BootDevice.Mode)
	case o.VirtualMedia != nil:
		return "virtualMedia " + string(o.VirtualMedia.State) + " " + o.VirtualMedia.URL
	}
	t.Fatalf("operation %+v is none of power, bootDevice and virtualMedia", o)
	return ""
}

func names(t *testing.T, ops []bmc.Operation) []string {
	t.Helper()
	var out []string
	for _, o := range ops {
		out = append(out, op(t, o))
	}
	return out
}

func hardware(firmware v1alpha2.FirmwareInterface, isoURL string) *v1alpha2.Hardware {
	h := &v1alpha2.Hardware{ObjectMeta: metav1.ObjectMeta{Name: "hw", Namespace: "ns"}}
	if firmware != "" {
		h.Spec.Platform = &v1alpha2.Platform{Firmware: firmware}
	}
	if isoURL != "" {
		h.Spec.OSIE = &v1alpha2.OSIE{ISOURL: isoURL}
	}
	return h
}

// A boot mode is always written on the operation, never left to the BMC's default: a Job whose BMC is a
// v1alpha1 Machine has no Hardware to say it.
func TestTaskBootOpsBootMode(t *testing.T) {
	tests := map[string]struct {
		hw   *v1alpha2.Hardware
		want bmc.BootDeviceMode
	}{
		"BIOS":                   {hw: hardware(v1alpha2.FirmwareInterfaceBIOS, ""), want: bmc.BootDeviceModeBIOS},
		"UEFI":                   {hw: hardware(v1alpha2.FirmwareInterfaceUEFI, ""), want: bmc.BootDeviceModeUEFI},
		"firmware unset is UEFI": {hw: hardware("", ""), want: bmc.BootDeviceModeUEFI},
		"no Hardware is UEFI":    {hw: nil, want: bmc.BootDeviceModeUEFI},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			for _, boot := range []*v1alpha2.Boot{netboot, isoboot} {
				pre, _ := TaskBootOps(spec("t", boot, taskRef), tt.hw)
				n := 0
				for _, o := range pre {
					if o.BootDevice == nil {
						continue
					}
					n++
					if o.BootDevice.Mode != tt.want {
						t.Errorf("%s: bootDevice mode = %q, want %q", boot.Method, o.BootDevice.Mode, tt.want)
					}
				}
				if n != 1 {
					t.Errorf("%s: %d bootDevice operations, want 1", boot.Method, n)
				}
			}
		})
	}
}

func TestTaskBootOps(t *testing.T) {
	bios := hardware(v1alpha2.FirmwareInterfaceBIOS, "http://osie/iso")
	custom := &v1alpha2.Boot{Method: v1alpha2.BootMethodCustomBoot, CustomBoot: &v1alpha2.CustomBoot{
		PreOperations: []bmc.Operation{
			{Power: new(bmc.PowerOperationOff)},
			{BootDevice: &bmc.BootDeviceOperation{Name: bmc.BootDeviceDisk}},
			{BootDevice: &bmc.BootDeviceOperation{Name: bmc.BootDeviceUSB, Mode: bmc.BootDeviceModeUEFI}},
		},
		PostOperations: []bmc.Operation{{Power: new(bmc.PowerOperationPowerCycle)}},
	}}
	tests := map[string]struct {
		boot      *v1alpha2.Boot
		hw        *v1alpha2.Hardware
		pre, post []string
	}{
		"netboot": {
			boot: netboot, hw: bios,
			pre: []string{"power Off", "bootDevice PXE BIOS", "power On"},
		},
		"isoboot": {
			boot: isoboot, hw: bios,
			pre:  []string{"power Off", "virtualMedia Ejected ", "virtualMedia Inserted http://example.com/x.iso", "bootDevice CDROM BIOS", "power On"},
			post: []string{"virtualMedia Ejected "},
		},
		"customboot fills the mode it leaves unset": {
			boot: custom, hw: bios,
			pre:  []string{"power Off", "bootDevice Disk BIOS", "bootDevice USB UEFI"},
			post: []string{"power PowerCycle"},
		},
		"only a netbootPolicy runs no operation": {boot: toggle, hw: bios},
		"no boot":                                {boot: nil, hw: bios},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			pre, post := TaskBootOps(spec("t", tt.boot, taskRef), tt.hw)
			if d := cmp.Diff(tt.pre, names(t, pre)); d != "" {
				t.Errorf("pre (-want +got):\n%s", d)
			}
			if d := cmp.Diff(tt.post, names(t, post)); d != "" {
				t.Errorf("post (-want +got):\n%s", d)
			}
		})
	}

	t.Run("the operations are copies", func(t *testing.T) {
		pre, _ := TaskBootOps(spec("t", custom, taskRef), bios)
		if custom.CustomBoot.PreOperations[1].BootDevice.Mode != "" {
			t.Error("TaskBootOps wrote the mode into the Workflow's operation")
		}
		pre[0].Power = nil
		if custom.CustomBoot.PreOperations[0].Power == nil {
			t.Error("TaskBootOps shares the Workflow's operations")
		}
	})
}

func TestISOBootFallsBackToOSIEISOURL(t *testing.T) {
	noURL := &v1alpha2.Boot{Method: v1alpha2.BootMethodISOBoot}
	tests := map[string]struct {
		boot *v1alpha2.Boot
		hw   *v1alpha2.Hardware
		want string
	}{
		"isoBoot.url wins":             {boot: isoboot, hw: hardware("", "http://osie/iso"), want: "http://example.com/x.iso"},
		"osie.isoURL when it has none": {boot: noURL, hw: hardware("", "http://osie/iso"), want: "http://osie/iso"},
		"empty isoBoot falls back too": {boot: &v1alpha2.Boot{Method: v1alpha2.BootMethodISOBoot, ISOBoot: &v1alpha2.ISOBoot{}}, hw: hardware("", "http://osie/iso"), want: "http://osie/iso"},
		"neither is set":               {boot: noURL, hw: hardware("", ""), want: ""},
		"no Hardware":                  {boot: noURL, hw: nil, want: ""},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			task := spec("t", tt.boot, taskRef)
			if got := ISOURL(task, tt.hw); got != tt.want {
				t.Errorf("ISOURL() = %q, want %q", got, tt.want)
			}
			pre, post := TaskBootOps(task, tt.hw)
			want := []string{"power Off", "virtualMedia Ejected ", "virtualMedia Inserted " + tt.want, "bootDevice CDROM UEFI", "power On"}
			if d := cmp.Diff(want, names(t, pre)); d != "" {
				t.Errorf("pre (-want +got):\n%s", d)
			}
			if d := cmp.Diff([]string{"virtualMedia Ejected "}, names(t, post)); d != "" {
				t.Errorf("post (-want +got):\n%s", d)
			}
		})
	}
}

func TestActivate(t *testing.T) {
	tests := map[string]struct {
		wf        *v1alpha2.Workflow
		want      []v1alpha2.WorkflowTaskState
		started   bool
		succeeded metav1.ConditionStatus
	}{
		"waits for its Agent": {
			wf:        workflow([]v1alpha2.WorkflowTask{spec("a", nil, taskRef)}, st("a", pending, aPending)),
			want:      []v1alpha2.WorkflowTaskState{waiting},
			succeeded: "",
		},
		"boots first": {
			wf:        workflow([]v1alpha2.WorkflowTask{spec("a", netboot, taskRef)}, st("a", pending, aPending)),
			want:      []v1alpha2.WorkflowTaskState{preparing},
			started:   true,
			succeeded: metav1.ConditionUnknown,
		},
		"a task that only boots, with nothing to do, succeeds": {
			wf:        workflow([]v1alpha2.WorkflowTask{spec("a", &v1alpha2.Boot{NetbootPolicy: v1alpha2.NetbootPolicyUnchanged}, nil)}, st("a", pending)),
			want:      []v1alpha2.WorkflowTaskState{succeeded},
			succeeded: metav1.ConditionTrue,
		},
		"a task that only boots goes straight to its post operations": {
			wf:      workflow([]v1alpha2.WorkflowTask{spec("a", isoboot, nil)}, st("a", preparing)),
			want:    []v1alpha2.WorkflowTaskState{finishing},
			started: false,
		},
		"the next task starts, not the one after": {
			wf:      workflow([]v1alpha2.WorkflowTask{spec("a", nil, taskRef), spec("b", nil, taskRef), spec("c", nil, taskRef)}, st("a", succeeded, aSucceeded), st("b", pending, aPending), st("c", pending, aPending)),
			want:    []v1alpha2.WorkflowTaskState{succeeded, waiting, pending},
			started: false,
		},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			if name == "a task that only boots goes straight to its post operations" {
				Prepared(tt.wf, 0, now)
			} else {
				Activate(tt.wf, now)
			}
			var got []v1alpha2.WorkflowTaskState
			for _, s := range tt.wf.Status.Tasks {
				got = append(got, s.State)
			}
			if d := cmp.Diff(tt.want, got); d != "" {
				t.Errorf("states (-want +got):\n%s", d)
			}
			if Started(tt.wf) != tt.started {
				t.Errorf("Started() = %v, want %v", Started(tt.wf), tt.started)
			}
			if tt.succeeded != "" {
				c := findSucceeded(tt.wf)
				if c == nil || c.Status != tt.succeeded {
					t.Errorf("Succeeded condition = %+v, want %s", c, tt.succeeded)
				}
			}
		})
	}
}

func findSucceeded(wf *v1alpha2.Workflow) *metav1.Condition {
	for i := range wf.Status.Conditions {
		if wf.Status.Conditions[i].Type == v1alpha2.WorkflowConditionSucceeded {
			return &wf.Status.Conditions[i]
		}
	}
	return nil
}

func TestAdvance(t *testing.T) {
	later := metav1.NewTime(now.Add(time.Minute))
	wf := workflow([]v1alpha2.WorkflowTask{spec("a", nil, taskRef), spec("b", netboot, taskRef), spec("c", isoboot, taskRef)},
		st("a", running, aRunning, aPending), st("b", pending, aPending), st("c", pending, aPending))

	// The first action succeeds: the second is next, in the same task.
	Advance(wf, now)
	if task, action, _ := Current(wf); task != 0 || action != 1 {
		t.Fatalf("Current() = %d, %d, want 0, 1", task, action)
	}
	if a := wf.Status.Tasks[0].Actions[0]; a.State != aSucceeded || !a.EndTime.Equal(&now) {
		t.Errorf("action 0 = %+v, want succeeded now", a)
	}
	if !Started(wf) {
		t.Error("the Workflow started")
	}

	// The last action succeeds: the next task boots before its Agent runs it.
	Advance(wf, later)
	if wf.Status.Tasks[0].State != succeeded || !wf.Status.Tasks[0].EndTime.Equal(&later) {
		t.Errorf("task 0 = %+v, want succeeded later", wf.Status.Tasks[0])
	}
	if wf.Status.Tasks[1].State != preparing || wf.Status.Tasks[2].State != pending {
		t.Errorf("states = %s, %s; want task 1 Preparing, task 2 Pending", wf.Status.Tasks[1].State, wf.Status.Tasks[2].State)
	}
	// Advancing a task that boots does not skip its boot.
	Advance(wf, later)
	if wf.Status.Tasks[1].State != preparing || wf.Status.Tasks[1].Actions[0].State != aPending {
		t.Errorf("Advance moved task 1 on before its boot ran: %+v", wf.Status.Tasks[1])
	}
	Prepared(wf, 1, later)
	if wf.Status.Tasks[1].State != waiting {
		t.Fatalf("task 1 = %s, want WaitingForAgent", wf.Status.Tasks[1].State)
	}
	Start(wf, later)
	if wf.Status.Tasks[1].State != running || wf.Status.Tasks[1].Actions[0].State != aRunning {
		t.Errorf("task 1 = %+v, want its action running", wf.Status.Tasks[1])
	}

	// Task 2 boots an ISO, which it ejects after its Task: Finishing before it succeeds.
	Advance(wf, later)
	if wf.Status.Tasks[1].State != succeeded || wf.Status.Tasks[2].State != preparing {
		t.Fatalf("states = %s, %s", wf.Status.Tasks[1].State, wf.Status.Tasks[2].State)
	}
	Prepared(wf, 2, later)
	Start(wf, later)
	Advance(wf, later)
	if wf.Status.Tasks[2].State != finishing {
		t.Fatalf("task 2 = %s, want Finishing", wf.Status.Tasks[2].State)
	}
	if Finished(wf) {
		t.Error("the Workflow finished before its last task did")
	}
	Complete(wf, 2, later)
	if !Finished(wf) || !Succeeded(wf) {
		t.Errorf("Succeeded condition = %+v, want true", findSucceeded(wf))
	}
	if _, _, ok := Current(wf); ok {
		t.Error("nothing is current after the last task")
	}
}

func TestFailTask(t *testing.T) {
	wf := workflow([]v1alpha2.WorkflowTask{spec("a", nil, taskRef), spec("b", nil, taskRef)},
		st("a", running, aSucceeded, aRunning), st("b", pending, aPending))
	FailTask(wf, 0, 1, v1alpha2.ReasonActionFailed, "exit 1", now)
	task, action := wf.Status.Tasks[0], wf.Status.Tasks[0].Actions[1]
	if task.State != failed || task.Reason != v1alpha2.ReasonActionFailed || task.Message != "exit 1" {
		t.Errorf("task = %+v", task)
	}
	if action.State != v1alpha2.ActionStateFailed || action.Reason != v1alpha2.ReasonActionFailed {
		t.Errorf("action = %+v", action)
	}
	if wf.Status.Tasks[0].Actions[0].State != aSucceeded {
		t.Error("a finished action changed")
	}
	if c := findSucceeded(wf); c == nil || c.Status != metav1.ConditionFalse || c.Reason != v1alpha2.ReasonActionFailed || c.Message != "exit 1" {
		t.Errorf("Succeeded condition = %+v", c)
	}
	if wf.Status.Tasks[1].State != pending {
		t.Error("the next task does not run")
	}
	// A failed task is not advanced.
	Advance(wf, now)
	if wf.Status.Tasks[0].State != failed || wf.Status.Tasks[0].Actions[1].State != v1alpha2.ActionStateFailed {
		t.Errorf("Advance changed a failed task: %+v", wf.Status.Tasks[0])
	}
}

func TestCheckIn(t *testing.T) {
	wf := workflow([]v1alpha2.WorkflowTask{{Name: "a", Target: v1alpha2.WorkflowTaskTarget{AgentID: "x"}, TaskRef: taskRef, RenderPolicy: v1alpha2.RenderPolicyOnCheckIn}},
		st("a", pending))
	if CheckIn(wf, now) {
		t.Error("a task that is not waiting for its Agent cannot check in")
	}
	Activate(wf, now)
	if wf.Status.Tasks[0].State != waiting {
		t.Fatalf("state = %s, want WaitingForAgent", wf.Status.Tasks[0].State)
	}
	if !CheckIn(wf, now) || wf.Status.Tasks[0].State != running || !Started(wf) {
		t.Errorf("CheckIn: %+v", wf.Status)
	}
	if CheckIn(wf, now) {
		t.Error("a task checks in once")
	}
}

func TestDisabled(t *testing.T) {
	wf := workflow(nil)
	if _, d := Disabled(wf); d {
		t.Error("an annotation-less Workflow is enabled")
	}
	wf.Annotations = map[string]string{AnnotationDisabled: "waiting for hardware"}
	if r, d := Disabled(wf); !d || r != "waiting for hardware" {
		t.Errorf("Disabled() = %q, %v", r, d)
	}
	wf.Annotations[AnnotationDisabled] = ""
	if _, d := Disabled(wf); d {
		t.Error("an annotation with no reason does not disable")
	}
}

// TestRenderSucceededSaysWhatRendered: the condition keeps the name v1alpha1 gave it, and its message
// says what rendered: Tasks, or for a Workflow run in v1alpha1 compatibility mode its Template.
func TestRenderSucceededSaysWhatRendered(t *testing.T) {
	for name, tt := range map[string]struct {
		set  func(*v1alpha2.Workflow, metav1.Time)
		want string
	}{
		"tasks":    {set: SetRenderSucceeded, want: "tasks rendered successfully"},
		"template": {set: SetTemplateRenderSucceeded, want: "template rendered successfully"},
	} {
		t.Run(name, func(t *testing.T) {
			wf := &v1alpha2.Workflow{ObjectMeta: metav1.ObjectMeta{Generation: 3}}
			SetRenderFailed(wf, "task late not found", metav1.NewTime(now.Add(-time.Minute)))

			tt.set(wf, now)

			want := []metav1.Condition{{
				Type: v1alpha2.TemplateRenderedSuccess, Status: metav1.ConditionTrue, Reason: ReasonRendered,
				Message: tt.want, ObservedGeneration: 3, LastTransitionTime: now,
			}}
			if d := cmp.Diff(want, wf.Status.Conditions); d != "" {
				t.Errorf("conditions (-want +got):\n%s", d)
			}
		})
	}
}
