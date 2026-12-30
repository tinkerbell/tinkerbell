// Package engine holds the rules of v1alpha2 Workflow progress that the Tink
// controller and the Tink server share: which boot operations apply around each
// Workflow Task, and how a Workflow moves from one action and task to the next.
//
// Everything here is a pure function of a Workflow's spec and status. There is no
// pointer to the current task or action: the current one is derived, as the first
// Workflow Task that has not succeeded and its first Action that has not.
//
// A Workflow Task goes through these states:
//
//	Pending -> Preparing -> WaitingForAgent -> Running -> Finishing -> Succeeded
//
// Preparing and Finishing are the boot operations that run before and after the
// Task; a Workflow Task without them skips the state. A Workflow Task that only
// boots (no taskRef) has no Agent: it goes from Preparing to Finishing.
//
// The tasks of a Workflow's status are its Workflow Tasks, rendered. Natively,
// status task j is spec.tasks[j]. A Workflow created through v1alpha1 that runs its
// Template in v1alpha1 compatibility mode has a single spec task holding the
// Hardware and boot options of the whole Workflow, and the status tasks are the
// Template's tasks: as in v1alpha1, its boot options apply before the first and
// after the last of them, and the state of its boot is kept on the first status task.
package engine

import (
	"github.com/tinkerbell/tinkerbell/api/conversion"
	v1alpha2 "github.com/tinkerbell/tinkerbell/api/v1alpha2/tinkerbell"
	"github.com/tinkerbell/tinkerbell/api/v1alpha2/tinkerbell/bmc"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// AnnotationDisabled holds the reason a Workflow does not start. Remove it to start the Workflow.
const AnnotationDisabled = "tinkerbell.org/disabled"

// ReasonSkipped is the reason of a Workflow Task that has nothing to run: all its Actions were skipped.
const ReasonSkipped = "NothingToRun"

// Compat reports whether wf runs in v1alpha1 compatibility mode (conversion.Compat).
func Compat(wf *v1alpha2.Workflow) bool { return conversion.Compat(wf) }

// Disabled returns the reason the tinkerbell.org/disabled annotation gives, and whether wf has one. An
// annotation without a reason does not disable the Workflow.
func Disabled(wf *v1alpha2.Workflow) (string, bool) {
	reason := wf.Annotations[AnnotationDisabled]
	return reason, reason != ""
}

// Started reports whether wf has started: it ran a boot operation or an Agent picked up a Task.
func Started(wf *v1alpha2.Workflow) bool {
	return wf.Status.StartTime != nil
}

// Finished reports whether wf has finished, its Succeeded condition True or False.
func Finished(wf *v1alpha2.Workflow) bool {
	c := apimeta.FindStatusCondition(wf.Status.Conditions, v1alpha2.WorkflowConditionSucceeded)
	return c != nil && c.Status != metav1.ConditionUnknown
}

// Succeeded reports whether wf finished successfully.
func Succeeded(wf *v1alpha2.Workflow) bool {
	return apimeta.IsStatusConditionTrue(wf.Status.Conditions, v1alpha2.WorkflowConditionSucceeded)
}

// CannotRender reports whether wf failed to render its Tasks, its TemplateRenderedSuccess condition
// False, and so cannot start.
func CannotRender(wf *v1alpha2.Workflow) bool {
	return apimeta.IsStatusConditionFalse(wf.Status.Conditions, v1alpha2.TemplateRenderedSuccess)
}

// ReasonRendered is the reason of the TemplateRenderedSuccess condition once the Tasks rendered.
const ReasonRendered = "Complete"

// SetRenderFailed records why wf's Tasks did not render in its TemplateRenderedSuccess condition.
func SetRenderFailed(wf *v1alpha2.Workflow, message string, now metav1.Time) {
	apimeta.SetStatusCondition(&wf.Status.Conditions, metav1.Condition{
		Type:               v1alpha2.TemplateRenderedSuccess,
		Status:             metav1.ConditionFalse,
		Reason:             v1alpha2.ReasonRenderFailed,
		Message:            message,
		ObservedGeneration: wf.Generation,
		LastTransitionTime: now,
	})
}

// SetRenderSucceeded records that wf's Tasks rendered in its TemplateRenderedSuccess condition. The
// condition has the name v1alpha1 gave it, which v1alpha1 clients read; what rendered are Tasks.
func SetRenderSucceeded(wf *v1alpha2.Workflow, now metav1.Time) {
	setRendered(wf, "tasks rendered successfully", now)
}

// SetTemplateRenderSucceeded records that the v1alpha1 Template of wf, a Workflow run in v1alpha1
// compatibility mode, rendered.
func SetTemplateRenderSucceeded(wf *v1alpha2.Workflow, now metav1.Time) {
	setRendered(wf, "template rendered successfully", now)
}

func setRendered(wf *v1alpha2.Workflow, message string, now metav1.Time) {
	apimeta.SetStatusCondition(&wf.Status.Conditions, metav1.Condition{
		Type:               v1alpha2.TemplateRenderedSuccess,
		Status:             metav1.ConditionTrue,
		Reason:             ReasonRendered,
		Message:            message,
		ObservedGeneration: wf.Generation,
		LastTransitionTime: now,
	})
}

// Current returns the index of the first status task that has not succeeded and, in it, the index of
// the first action that has not, or -1 when the task has none left (it is Finishing, or not rendered
// yet). ok is false when every task has succeeded, or there are none.
func Current(wf *v1alpha2.Workflow) (task, action int, ok bool) {
	for j := range wf.Status.Tasks {
		t := &wf.Status.Tasks[j]
		if t.State == v1alpha2.WorkflowTaskStateSucceeded {
			continue
		}
		action = -1
		for k := range t.Actions {
			if t.Actions[k].State != v1alpha2.ActionStateSucceeded {
				action = k
				break
			}
		}
		return j, action, true
	}
	return -1, -1, false
}

// SpecIndex returns the index of the spec task that status task j runs, or -1. Natively that is the
// task of its name; in compatibility mode there is the one.
func SpecIndex(wf *v1alpha2.Workflow, j int) int {
	if j < 0 || j >= len(wf.Status.Tasks) || len(wf.Spec.Tasks) == 0 {
		return -1
	}
	if Compat(wf) {
		return 0
	}
	for i := range wf.Spec.Tasks {
		if wf.Spec.Tasks[i].Name == wf.Status.Tasks[j].Name {
			return i
		}
	}
	if j < len(wf.Spec.Tasks) {
		return j
	}
	return -1
}

// BootHolder returns the index of the status task that holds the boot state (jobs and netboot times)
// of status task j: the task itself, or in compatibility mode the first.
func BootHolder(wf *v1alpha2.Workflow, j int) int {
	if Compat(wf) {
		return 0
	}
	return j
}

// HardwareRef returns the Hardware status task j runs against, or nil when it has none. In
// compatibility mode every task runs against the Hardware of the Workflow. Its namespace is the Workflow's.
func HardwareRef(wf *v1alpha2.Workflow, j int) *v1alpha2.SimpleReference {
	i := SpecIndex(wf, j)
	if i < 0 {
		return nil
	}
	ref := wf.Spec.Tasks[i].Target.HardwareRef
	if ref == nil || ref.Name == "" {
		return nil
	}
	out := *ref
	return &out
}

// BootOnly reports whether status task j only boots: its spec task has no taskRef, so it has no Agent
// and no actions.
func BootOnly(wf *v1alpha2.Workflow, j int) bool {
	i := SpecIndex(wf, j)
	return i >= 0 && !Compat(wf) && wf.Spec.Tasks[i].TaskRef == nil
}

// Boot is the boot options a Workflow Task applies to its Hardware.
type Boot struct {
	// Index is the spec.tasks entry the options come from.
	Index int
	// Task is that Workflow Task.
	Task v1alpha2.WorkflowTask
	// Hardware is the name of the Hardware they apply to, in the Workflow's namespace.
	Hardware string
}

// Pre reports whether b has work to do before its task runs: boot operations, or allowing netboot.
func (b *Boot) Pre() bool { return b != nil && PreWork(b.Task) }

// Post reports whether b has work to do after its task succeeds: boot operations, or disallowing netboot.
func (b *Boot) Post() bool { return b != nil && PostWork(b.Task) }

// NetbootEnabledDuringTask reports whether t allows netboot while it runs.
func NetbootEnabledDuringTask(t v1alpha2.WorkflowTask) bool {
	return t.Boot != nil && t.Boot.NetbootPolicy == v1alpha2.NetbootPolicyEnabledDuringTask
}

// PreWork reports whether t has anything to do before its Task: allowing netboot, or a boot method
// with operations to run.
func PreWork(t v1alpha2.WorkflowTask) bool {
	if t.Boot == nil {
		return false
	}
	if NetbootEnabledDuringTask(t) {
		return true
	}
	switch t.Boot.Method {
	case v1alpha2.BootMethodNetboot, v1alpha2.BootMethodISOBoot:
		return true
	case v1alpha2.BootMethodCustomBoot:
		return t.Boot.CustomBoot != nil && len(t.Boot.CustomBoot.PreOperations) > 0
	}
	return false
}

// PostWork reports whether t has anything to do after its Task succeeds: disallowing netboot, ejecting
// an ISO, or CustomBoot post operations.
func PostWork(t v1alpha2.WorkflowTask) bool {
	if t.Boot == nil {
		return false
	}
	if NetbootEnabledDuringTask(t) {
		return true
	}
	switch t.Boot.Method {
	case v1alpha2.BootMethodISOBoot:
		return true
	case v1alpha2.BootMethodCustomBoot:
		return t.Boot.CustomBoot != nil && len(t.Boot.CustomBoot.PostOperations) > 0
	case v1alpha2.BootMethodNetboot:
		// Netbooting needs nothing undone.
	}
	return false
}

// BootBefore returns the boot options to apply before status task j, or nil. In compatibility mode
// they apply before the first task that runs anything.
func BootBefore(wf *v1alpha2.Workflow, j int) *Boot {
	if Compat(wf) && j != firstWithActions(wf) {
		return nil
	}
	return bootOf(wf, j)
}

// BootAfter returns the boot options to apply after status task j succeeds, or nil. In compatibility
// mode they apply after the last task that runs anything.
func BootAfter(wf *v1alpha2.Workflow, j int) *Boot {
	if Compat(wf) && j != lastWithActions(wf) {
		return nil
	}
	return bootOf(wf, j)
}

func firstWithActions(wf *v1alpha2.Workflow) int {
	for i := range wf.Status.Tasks {
		if len(wf.Status.Tasks[i].Actions) > 0 {
			return i
		}
	}
	return 0
}

func lastWithActions(wf *v1alpha2.Workflow) int {
	for i := len(wf.Status.Tasks) - 1; i >= 0; i-- {
		if len(wf.Status.Tasks[i].Actions) > 0 {
			return i
		}
	}
	return len(wf.Status.Tasks) - 1
}

func bootOf(wf *v1alpha2.Workflow, j int) *Boot {
	i := SpecIndex(wf, j)
	if i < 0 {
		return nil
	}
	t := wf.Spec.Tasks[i]
	if t.Boot == nil || t.Target.HardwareRef == nil {
		return nil
	}
	return &Boot{Index: i, Task: *t.DeepCopy(), Hardware: t.Target.HardwareRef.Name}
}

// ISOURL returns the ISO an ISOBoot task boots: the URL of its isoBoot, else the isoURL of the
// Hardware's osie. It is empty when neither is set. hw may be nil.
func ISOURL(t v1alpha2.WorkflowTask, hw *v1alpha2.Hardware) string {
	if t.Boot != nil && t.Boot.ISOBoot != nil && t.Boot.ISOBoot.URL != "" {
		return t.Boot.ISOBoot.URL
	}
	if hw != nil && hw.Spec.OSIE != nil {
		return hw.Spec.OSIE.ISOURL
	}
	return ""
}

// BootMode returns the boot device mode a BMC Job boots hw with, UEFI unless its platform is BIOS. It is
// always spelled out on the operations: a Job whose BMC is a v1alpha1 Machine has no Hardware to say it.
func BootMode(hw *v1alpha2.Hardware) bmc.BootDeviceMode {
	return conversion.HardwareBootDeviceMode(hw)
}

// TaskBootOps returns the BMC operations that boot hw for t: pre runs before its Task, post after its
// Task succeeds.
//
//   - Netboot: power Off, boot from PXE, power On.
//   - ISOBoot: power Off, eject, insert the ISO (see ISOURL), boot from CDROM, power On; then eject.
//     The BMC's virtualMediaDevice replaces CDROM in the Job's execution.
//   - CustomBoot: the operations of customBoot.
//
// Every boot device operation names its mode, UEFI or BIOS as hw boots with. The operations are
// copies. hw may be nil, which means UEFI.
func TaskBootOps(t v1alpha2.WorkflowTask, hw *v1alpha2.Hardware) (pre, post []bmc.Operation) {
	if t.Boot == nil {
		return nil, nil
	}
	mode := BootMode(hw)
	switch t.Boot.Method {
	case v1alpha2.BootMethodNetboot:
		pre = []bmc.Operation{
			power(bmc.PowerOperationOff),
			bootDevice(bmc.BootDevicePXE, mode),
			power(bmc.PowerOperationOn),
		}
	case v1alpha2.BootMethodISOBoot:
		pre = []bmc.Operation{
			power(bmc.PowerOperationOff),
			media(bmc.VirtualMediaStateEjected, ""),
			media(bmc.VirtualMediaStateInserted, ISOURL(t, hw)),
			bootDevice(bmc.BootDeviceCDROM, mode),
			power(bmc.PowerOperationOn),
		}
		post = []bmc.Operation{media(bmc.VirtualMediaStateEjected, "")}
	case v1alpha2.BootMethodCustomBoot:
		if c := t.Boot.CustomBoot; c != nil {
			pre, post = conversion.WithBootDeviceMode(c.PreOperations, mode), conversion.WithBootDeviceMode(c.PostOperations, mode)
		}
	}
	return pre, post
}

func power(p bmc.PowerOperation) bmc.Operation { return bmc.Operation{Power: &p} }

func bootDevice(d bmc.BootDevice, mode bmc.BootDeviceMode) bmc.Operation {
	return bmc.Operation{BootDevice: &bmc.BootDeviceOperation{Name: d, Mode: mode}}
}

func media(state bmc.VirtualMediaState, url string) bmc.Operation {
	return bmc.Operation{VirtualMedia: &bmc.VirtualMediaOperation{Kind: bmc.VirtualMediaCD, State: state, URL: url}}
}

// SetSucceeded sets the Succeeded condition of wf, which summarizes it.
func SetSucceeded(wf *v1alpha2.Workflow, status metav1.ConditionStatus, reason, message string, now metav1.Time) {
	apimeta.SetStatusCondition(&wf.Status.Conditions, metav1.Condition{
		Type:               v1alpha2.WorkflowConditionSucceeded,
		Status:             status,
		Reason:             reason,
		Message:            message,
		ObservedGeneration: wf.Generation,
		LastTransitionTime: now,
	})
}

// begin records that wf acted: it sets its start time, once, and makes it Running.
func begin(wf *v1alpha2.Workflow, now metav1.Time) {
	if wf.Status.StartTime == nil {
		wf.Status.StartTime = now.DeepCopy()
	}
	SetSucceeded(wf, metav1.ConditionUnknown, v1alpha2.ReasonRunning, "", now)
}

// Activate makes the current Workflow Task start, when it is Pending: its boot operations run first
// (Preparing), else it waits for its Agent (WaitingForAgent). A task that only boots and has nothing
// to do succeeds. When every task has succeeded, the Workflow has.
func Activate(wf *v1alpha2.Workflow, now metav1.Time) {
	j, _, ok := Current(wf)
	if !ok {
		if len(wf.Status.Tasks) > 0 && !Finished(wf) {
			SetSucceeded(wf, metav1.ConditionTrue, v1alpha2.ReasonSucceeded, "", now)
		}
		return
	}
	t := &wf.Status.Tasks[j]
	if t.State != v1alpha2.WorkflowTaskStatePending {
		return
	}
	if BootBefore(wf, j).Pre() {
		t.State = v1alpha2.WorkflowTaskStatePreparing
		t.StartTime = timeOr(t.StartTime, now)
		begin(wf, now)
		return
	}
	markPrepared(wf, j, now)
}

// Prepared records that the boot operations that run before status task j are done, or that it had
// none: it waits for its Agent, or when it only boots, goes on to its post operations.
func Prepared(wf *v1alpha2.Workflow, j int, now metav1.Time) {
	if j < 0 || j >= len(wf.Status.Tasks) {
		return
	}
	markPrepared(wf, j, now)
}

func markPrepared(wf *v1alpha2.Workflow, j int, now metav1.Time) {
	t := &wf.Status.Tasks[j]
	if BootOnly(wf, j) {
		t.State = v1alpha2.WorkflowTaskStateRunning
		t.StartTime = timeOr(t.StartTime, now)
		finishActions(wf, j, now)
		return
	}
	t.State = v1alpha2.WorkflowTaskStateWaitingForAgent
}

// CheckIn records that the Agent of the current Workflow Task picked it up, before it has a first
// Action to run: the task is Running. Tasks that render when their Agent checks in (renderPolicy
// OnCheckIn) are rendered from this state. It reports whether a task checked in.
func CheckIn(wf *v1alpha2.Workflow, now metav1.Time) bool {
	j, _, ok := Current(wf)
	if !ok {
		return false
	}
	t := &wf.Status.Tasks[j]
	if t.State != v1alpha2.WorkflowTaskStateWaitingForAgent {
		return false
	}
	t.State = v1alpha2.WorkflowTaskStateRunning
	t.StartTime = timeOr(t.StartTime, now)
	begin(wf, now)
	return true
}

// Start records that the Agent was given the current Action, which now runs. The current Workflow Task
// is Running.
func Start(wf *v1alpha2.Workflow, now metav1.Time) {
	j, a, ok := Current(wf)
	if !ok || a < 0 {
		return
	}
	t := &wf.Status.Tasks[j]
	switch t.State {
	case v1alpha2.WorkflowTaskStatePending, v1alpha2.WorkflowTaskStateWaitingForAgent, v1alpha2.WorkflowTaskStateRunning:
	default:
		return
	}
	t.State = v1alpha2.WorkflowTaskStateRunning
	t.StartTime = timeOr(t.StartTime, now)
	act := &t.Actions[a]
	if act.State == v1alpha2.ActionStatePending {
		act.State = v1alpha2.ActionStateRunning
		act.StartTime = timeOr(act.StartTime, now)
	}
	begin(wf, now)
}

// Advance records that the current Action succeeded, and moves the Workflow on: to its next Action,
// else to the boot operations that run after the task (Finishing), else to the next task (see
// Complete). After the last task the Workflow has succeeded.
func Advance(wf *v1alpha2.Workflow, now metav1.Time) {
	j, a, ok := Current(wf)
	if !ok {
		return
	}
	t := &wf.Status.Tasks[j]
	if t.State == v1alpha2.WorkflowTaskStateFailed || t.State == v1alpha2.WorkflowTaskStateFinishing || t.State == v1alpha2.WorkflowTaskStatePreparing {
		return
	}
	t.State = v1alpha2.WorkflowTaskStateRunning
	t.StartTime = timeOr(t.StartTime, now)
	begin(wf, now)
	if a < 0 {
		finishActions(wf, j, now)
		return
	}
	act := &t.Actions[a]
	act.State = v1alpha2.ActionStateSucceeded
	act.StartTime = timeOr(act.StartTime, now)
	act.EndTime = now.DeepCopy()
	if _, a2, _ := Current(wf); a2 >= 0 {
		return
	}
	finishActions(wf, j, now)
}

// finishActions moves status task j, whose actions all succeeded, on to the boot operations that run
// after it, or when it has none to its end.
func finishActions(wf *v1alpha2.Workflow, j int, now metav1.Time) {
	if BootAfter(wf, j).Post() {
		wf.Status.Tasks[j].State = v1alpha2.WorkflowTaskStateFinishing
		return
	}
	Complete(wf, j, now)
}

// Complete records that status task j succeeded, its post boot operations done, and starts the next
// task. After the last the Workflow has succeeded.
func Complete(wf *v1alpha2.Workflow, j int, now metav1.Time) {
	if j < 0 || j >= len(wf.Status.Tasks) {
		return
	}
	t := &wf.Status.Tasks[j]
	t.State = v1alpha2.WorkflowTaskStateSucceeded
	t.EndTime = now.DeepCopy()
	Activate(wf, now)
}

// FailTask records that status task j failed, and with it the Workflow: the task, and its Action a
// (-1 for none), are Failed with reason and message. A task that already failed keeps its reason.
func FailTask(wf *v1alpha2.Workflow, j, a int, reason, message string, now metav1.Time) {
	if j < 0 || j >= len(wf.Status.Tasks) {
		return
	}
	t := &wf.Status.Tasks[j]
	if t.State != v1alpha2.WorkflowTaskStateFailed {
		t.State, t.Reason, t.Message = v1alpha2.WorkflowTaskStateFailed, reason, message
		t.EndTime = now.DeepCopy()
		t.StartTime = timeOr(t.StartTime, now)
	}
	if a >= 0 && a < len(t.Actions) && t.Actions[a].State != v1alpha2.ActionStateSucceeded {
		act := &t.Actions[a]
		act.State, act.Reason, act.Message = v1alpha2.ActionStateFailed, reason, message
		act.StartTime = timeOr(act.StartTime, now)
		act.EndTime = now.DeepCopy()
	}
	SetSucceeded(wf, metav1.ConditionFalse, t.Reason, t.Message, now)
}

func timeOr(t *metav1.Time, now metav1.Time) *metav1.Time {
	if t != nil {
		return t
	}
	return now.DeepCopy()
}

// SetSucceededIfUnset gives wf the Succeeded condition, Unknown and Pending, if it has none.
func SetSucceededIfUnset(wf *v1alpha2.Workflow, now metav1.Time) {
	if apimeta.FindStatusCondition(wf.Status.Conditions, v1alpha2.WorkflowConditionSucceeded) == nil {
		SetSucceeded(wf, metav1.ConditionUnknown, v1alpha2.ReasonPending, "", now)
	}
}
