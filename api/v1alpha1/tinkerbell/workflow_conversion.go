package tinkerbell

import (
	"fmt"
	"maps"
	"reflect"
	"slices"
	"time"

	"github.com/tinkerbell/tinkerbell/api/internal/convert"
	"github.com/tinkerbell/tinkerbell/api/v1alpha1/bmc"
	"sigs.k8s.io/controller-runtime/pkg/conversion"

	v1alpha2 "github.com/tinkerbell/tinkerbell/api/v1alpha2/tinkerbell"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
)

const (
	// AnnotationTemplate names the deprecated v1alpha1 Template, in the Workflow's
	// namespace, that a v1alpha2 Workflow converted from v1alpha1 renders its
	// Tasks from. Workflows with this annotation and no Task references are run
	// in v1alpha1 compatibility mode: the Template is rendered with v1alpha1
	// template data, as before.
	AnnotationTemplate = "tinkerbell.org/v1alpha1-template"

	// annotationDisabled holds the reason a Workflow does not start. v1alpha1's spec.disabled is its
	// presence.
	annotationDisabled = "tinkerbell.org/disabled"

	// disabledByV1Alpha1 is the reason a conversion gives a Workflow that v1alpha1 disabled.
	disabledByV1Alpha1 = "v1alpha1 spec.disabled"

	// compatTaskName is the name of the one task of a Workflow converted from v1alpha1, which has no
	// task list: the Template's tasks are the Workflow's.
	compatTaskName = "template"
)

// StateToV1Alpha1 returns the v1alpha1 state of a v1alpha2 task state. v1alpha1 has no state for a task
// that has not started (its state is empty), and none for a Timeout, which v1alpha2 reports as a
// Failed task with the reason TimedOut.
func StateToV1Alpha1(s v1alpha2.WorkflowTaskState) WorkflowState {
	switch s {
	case v1alpha2.WorkflowTaskStatePreparing:
		return WorkflowStatePreparing
	case v1alpha2.WorkflowTaskStateWaitingForAgent:
		return WorkflowStatePending
	case v1alpha2.WorkflowTaskStateRunning:
		return WorkflowStateRunning
	case v1alpha2.WorkflowTaskStateFinishing:
		return WorkflowStatePost
	case v1alpha2.WorkflowTaskStateSucceeded:
		return WorkflowStateSuccess
	case v1alpha2.WorkflowTaskStateFailed:
		return WorkflowStateFailed
	case v1alpha2.WorkflowTaskStatePending:
		return ""
	}
	return ""
}

// StateToV1Alpha2 returns the v1alpha2 task state of a v1alpha1 workflow state. The deprecated
// "STATE_PENDING" maps to a pending workflow, and a timeout to a failed task.
func StateToV1Alpha2(s WorkflowState) v1alpha2.WorkflowTaskState {
	switch s {
	case WorkflowStatePreparing:
		return v1alpha2.WorkflowTaskStatePreparing
	case WorkflowStatePending, "STATE_PENDING":
		return v1alpha2.WorkflowTaskStateWaitingForAgent
	case WorkflowStateRunning:
		return v1alpha2.WorkflowTaskStateRunning
	case WorkflowStatePost:
		return v1alpha2.WorkflowTaskStateFinishing
	case WorkflowStateSuccess:
		return v1alpha2.WorkflowTaskStateSucceeded
	case WorkflowStateFailed, WorkflowStateTimeout:
		return v1alpha2.WorkflowTaskStateFailed
	}
	return v1alpha2.WorkflowTaskStatePending
}

// workflowV2Status is the v1alpha2 Workflow data v1alpha1 cannot represent outside the spec: why the
// Workflow is disabled, which v1alpha1 only says as a boolean.
type workflowV2Status struct {
	DisabledReason string `json:"disabledReason,omitempty"`
}

// workflowV1Status is the v1alpha1 Workflow status data v1alpha2 cannot represent: the status the
// object was converted from, restored while the v1alpha2 status it produced is unchanged.
type workflowV1Status struct {
	Status     WorkflowStatus `json:"status,omitempty"`
	StatusHash string         `json:"statusHash,omitempty"`
}

// ConvertTo converts the Workflow to the hub version, v1alpha2.
func (wf *Workflow) ConvertTo(dstRaw conversion.Hub) error {
	src := wf
	dst, ok := dstRaw.(*v1alpha2.Workflow)
	if !ok {
		return fmt.Errorf("converting Workflow to the hub: got %T, want *v1alpha2.Workflow", dstRaw)
	}
	dst.ObjectMeta = *src.ObjectMeta.DeepCopy()
	dst.SetGroupVersionKind(v1alpha2.GroupVersion.WithKind("Workflow"))

	var hub convert.Stash[v1alpha2.WorkflowSpec, workflowV2Status]
	found, err := convert.TakeStash(src, dst, convert.AnnotationV1Alpha2, &hub)
	if err != nil {
		return err
	}
	convert.DropAnnotation(dst, convert.AnnotationV1Alpha1)
	convert.DropAnnotation(dst, AnnotationTemplate)
	if src.Spec.TemplateRef != "" {
		setAnnotation(dst, AnnotationTemplate, src.Spec.TemplateRef)
	}
	// spec.disabled is the presence of the annotation; v1alpha2's spec cannot change, so it has no field.
	if convert.Deref(src.Spec.Disabled) {
		reason := convert.OrDefault(hub.Status.DisabledReason, disabledByV1Alpha1)
		setAnnotation(dst, annotationDisabled, reason)
	} else {
		convert.DropAnnotation(dst, annotationDisabled)
	}
	// (v1alpha1 clients see the annotation as spec.disabled, so they are not shown it as well.)

	mapped := workflowSpecToV2(src.Spec, src.Namespace)
	dst.Spec = mapped
	if found {
		h, err := convert.HashOf(src.Spec)
		if err != nil {
			return err
		}
		if h == hub.SpecHash {
			dst.Spec = hub.Spec
		} else {
			restoreWorkflowV2(&dst.Spec, hub.Spec)
		}
	}
	dst.Status = workflowStatusToV2(src.Status)

	h, err := convert.HashOf(dst.Spec)
	if err != nil {
		return err
	}
	var status workflowV1Status
	if !reflect.DeepEqual(src.Status, WorkflowStatus{}) {
		sh, err := convert.HashOf(dst.Status)
		if err != nil {
			return err
		}
		status = workflowV1Status{Status: src.Status, StatusHash: sh}
	}
	return convert.PutStash(dst, convert.AnnotationV1Alpha1, convert.NewStash(src.Spec, h, status))
}

// ConvertFrom converts the hub version, v1alpha2, to this Workflow.
func (wf *Workflow) ConvertFrom(srcRaw conversion.Hub) error {
	dst := wf
	src, ok := srcRaw.(*v1alpha2.Workflow)
	if !ok {
		return fmt.Errorf("converting Workflow from the hub: got %T, want *v1alpha2.Workflow", srcRaw)
	}
	dst.ObjectMeta = *src.ObjectMeta.DeepCopy()
	dst.SetGroupVersionKind(GroupVersion.WithKind("Workflow"))

	var spoke convert.Stash[WorkflowSpec, workflowV1Status]
	found, err := convert.TakeStash(src, dst, convert.AnnotationV1Alpha1, &spoke)
	if err != nil {
		return err
	}
	convert.DropAnnotation(dst, convert.AnnotationV1Alpha2)
	convert.DropAnnotation(dst, AnnotationTemplate)
	convert.DropAnnotation(dst, annotationDisabled)

	mapped := workflowSpecToV1(src.Spec)
	mapped.TemplateRef = src.Annotations[AnnotationTemplate]
	reason, disabled := disabledFromAnnotation(src.Annotations)
	mapped.Disabled = disabled
	dst.Spec = mapped
	if found {
		h, err := convert.HashOf(src.Spec)
		if err != nil {
			return err
		}
		if h == spoke.SpecHash {
			dst.Spec = spoke.Spec
			if mapped.TemplateRef != "" {
				dst.Spec.TemplateRef = mapped.TemplateRef
			}
			// The annotation is what disables the Workflow, whatever the stash says.
			if mapped.Disabled != nil || convert.Deref(dst.Spec.Disabled) {
				dst.Spec.Disabled = mapped.Disabled
			}
		} else {
			restoreWorkflowV1(&dst.Spec, spoke.Spec)
		}
	}
	dst.Status = workflowStatusToV1(src.Status, src.Spec.TimeoutSeconds)
	if found && spoke.Status.StatusHash != "" {
		if sh, err := convert.HashOf(src.Status); err == nil && sh == spoke.Status.StatusHash {
			dst.Status = spoke.Status.Status
		}
	}

	h, err := convert.HashOf(dst.Spec)
	if err != nil {
		return err
	}
	return convert.PutStash(dst, convert.AnnotationV1Alpha2, convert.NewStash(src.Spec, h, workflowV2Status{DisabledReason: reason}))
}

func setAnnotation(obj metav1.Object, key, value string) {
	ann := maps.Clone(obj.GetAnnotations())
	if ann == nil {
		ann = map[string]string{}
	}
	ann[key] = value
	obj.SetAnnotations(ann)
}

// disabledFromAnnotation returns the v1alpha1 spec.disabled an annotation says: true when the
// annotation is present, and no value when it is not.
func disabledFromAnnotation(ann map[string]string) (reason string, disabled *bool) {
	reason, ok := ann[annotationDisabled]
	if !ok {
		return "", nil
	}
	return reason, convert.Ptr(true)
}

func workflowSpecToV2(s WorkflowSpec, _ string) v1alpha2.WorkflowSpec {
	d := v1alpha2.WorkflowSpec{}
	if len(s.HardwareMap) > 0 {
		d.Vars = maps.Clone(s.HardwareMap)
	}
	// A v1alpha1 Workflow has one Hardware and its boot options, and runs its Template, which v1alpha2
	// spells as one task that only boots. A v1alpha2 task needs a taskRef or a boot, and a boot needs a
	// Hardware, so without a hardwareRef there is no task (the boot options stay in the stash).
	if s.HardwareRef != "" {
		boot := bootOptionsToV2(s.BootOptions)
		if boot == nil {
			boot = &v1alpha2.Boot{NetbootPolicy: v1alpha2.NetbootPolicyUnchanged}
		}
		d.Tasks = []v1alpha2.WorkflowTask{{
			Name:         compatTaskName,
			Target:       v1alpha2.WorkflowTaskTarget{HardwareRef: &v1alpha2.SimpleReference{Name: s.HardwareRef}},
			RenderPolicy: v1alpha2.RenderPolicyOnCreate,
			Boot:         boot,
		}}
	}
	return d
}

func workflowSpecToV1(s v1alpha2.WorkflowSpec) WorkflowSpec {
	d := WorkflowSpec{}
	if len(s.Vars) > 0 {
		d.HardwareMap = maps.Clone(s.Vars)
	}
	for _, t := range s.Tasks {
		if d.HardwareRef == "" && t.Target.HardwareRef != nil {
			d.HardwareRef = t.Target.HardwareRef.Name
		}
		if t.Boot != nil && !convert.IsNoopBoot(*t.Boot) && reflect.DeepEqual(d.BootOptions, BootOptions{}) {
			d.BootOptions = bootOptionsToV1(*t.Boot)
		}
	}
	return d
}

func bootOptionsToV2(b BootOptions) *v1alpha2.Boot {
	if reflect.DeepEqual(b, BootOptions{}) {
		return nil
	}
	out := &v1alpha2.Boot{}
	if b.ToggleAllowNetboot {
		out.NetbootPolicy = v1alpha2.NetbootPolicyEnabledDuringTask
	}
	switch b.BootMode {
	case BootModeNetboot:
		out.Method = v1alpha2.BootMethodNetboot
	case BootModeISO, BootModeIsoboot:
		out.Method = v1alpha2.BootMethodISOBoot
		out.ISOBoot = &v1alpha2.ISOBoot{URL: b.ISOURL}
	case BootModeCustomboot:
		out.Method = v1alpha2.BootMethodCustomBoot
		out.CustomBoot = &v1alpha2.CustomBoot{
			PreOperations:  bmc.ActionsToV1Alpha2Operations(b.CustombootConfig.PreparingActions),
			PostOperations: bmc.ActionsToV1Alpha2Operations(b.CustombootConfig.PostActions),
		}
	}
	if out.IsZero() {
		return nil
	}
	return out
}

func bootOptionsToV1(b v1alpha2.Boot) BootOptions {
	out := BootOptions{ToggleAllowNetboot: b.NetbootPolicy == v1alpha2.NetbootPolicyEnabledDuringTask}
	switch b.Method {
	case v1alpha2.BootMethodNetboot:
		out.BootMode = BootModeNetboot
	case v1alpha2.BootMethodISOBoot:
		out.BootMode = BootModeIsoboot
	case v1alpha2.BootMethodCustomBoot:
		out.BootMode = BootModeCustomboot
	}
	if b.ISOBoot != nil {
		out.ISOURL = b.ISOBoot.URL
	}
	if b.CustomBoot != nil {
		out.CustombootConfig = CustombootConfig{
			PreparingActions: bmc.OperationsToV1Alpha1Actions(b.CustomBoot.PreOperations),
			PostActions:      bmc.OperationsToV1Alpha1Actions(b.CustomBoot.PostOperations),
		}
	}
	return out
}

// restoreWorkflowV2 keeps the v1alpha2 spec v1alpha1 cannot express when a
// v1alpha1 client changed a Workflow that came from v1alpha2. s is the spec
// mapped from the changed v1alpha1 object. v1alpha1 sees all vars as its
// hardwareMap, and the first task's Hardware and boot options, so the rest of
// the tasks, with the other fields, are kept.
func restoreWorkflowV2(s *v1alpha2.WorkflowSpec, hub v1alpha2.WorkflowSpec) {
	s.Agents = hub.Agents
	s.References = hub.References
	s.TimeoutSeconds = hub.TimeoutSeconds
	s.Env = hub.Env
	s.Volumes = hub.Volumes
	if len(hub.Tasks) == 0 {
		return
	}
	tasks := slices.Clone(hub.Tasks)
	if len(s.Tasks) > 0 {
		// v1alpha1 changed the Hardware and boot options of the task it shows.
		if tasks[0].Target.HardwareRef != nil {
			tasks[0].Target.HardwareRef = s.Tasks[0].Target.HardwareRef
		}
		// Keep the boot v1alpha1 shows unchanged: it has no place for everything a boot holds.
		if !reflect.DeepEqual(v1BootOptions(tasks[0].Boot), v1BootOptions(s.Tasks[0].Boot)) {
			tasks[0].Boot = s.Tasks[0].Boot
			if tasks[0].Boot != nil && convert.IsNoopBoot(*tasks[0].Boot) && tasks[0].TaskRef != nil {
				tasks[0].Boot = nil
			}
		}
	} else if tasks[0].Target.HardwareRef != nil {
		tasks[0].Target.HardwareRef = nil
		tasks[0].Boot = nil
		if tasks[0].TaskRef == nil {
			tasks = tasks[1:]
		}
	}
	s.Tasks = tasks
}

// v1BootOptions is what v1alpha1 shows of a task's boot.
func v1BootOptions(b *v1alpha2.Boot) BootOptions {
	if b == nil || convert.IsNoopBoot(*b) {
		return BootOptions{}
	}
	return bootOptionsToV1(*b)
}

// restoreWorkflowV1 keeps the v1alpha1 spec v1alpha2 cannot express when a
// v1alpha2 client changed a Workflow that came from
func restoreWorkflowV1(s *WorkflowSpec, spoke WorkflowSpec) {
	if s.TemplateRef == "" {
		s.TemplateRef = spoke.TemplateRef
	}
	// An explicit disabled: false is the same as none in v1alpha2.
	if s.Disabled == nil && spoke.Disabled != nil && !*spoke.Disabled {
		s.Disabled = convert.CopyPtr(spoke.Disabled)
	}
	// Boot options without a hardwareRef have no v1alpha2 task to live in.
	if spoke.HardwareRef == "" && s.HardwareRef == "" && reflect.DeepEqual(s.BootOptions, BootOptions{}) {
		s.BootOptions = spoke.BootOptions
	}
	if s.BootOptions.BootMode == BootModeIsoboot && spoke.BootOptions.BootMode == BootModeISO {
		s.BootOptions.BootMode = BootModeISO
	}
	// Keep the original BMC actions where they still mean the same operations
	// (e.g. the deprecated oneTimeBootDeviceAction).
	cur, orig := &s.BootOptions.CustombootConfig, spoke.BootOptions.CustombootConfig
	if reflect.DeepEqual(bmc.ActionsToV1Alpha2Operations(cur.PreparingActions), bmc.ActionsToV1Alpha2Operations(orig.PreparingActions)) {
		cur.PreparingActions = orig.PreparingActions
	}
	if reflect.DeepEqual(bmc.ActionsToV1Alpha2Operations(cur.PostActions), bmc.ActionsToV1Alpha2Operations(orig.PostActions)) {
		cur.PostActions = orig.PostActions
	}
}

// epoch stands for a time a conversion has no record of: v1alpha2 times that must be set but that
// v1alpha1 only knew as a flag.
var epoch = metav1.Unix(0, 0)

// currentTask returns the index of the task a v1alpha1 status is at: the one its current state names,
// else the first one that has an action not yet successful, else len(tasks).
func currentTask(s WorkflowStatus) int {
	if c := s.CurrentState; c != nil && c.TaskID != "" {
		for i, t := range s.Tasks {
			if t.ID == c.TaskID {
				return i
			}
		}
	}
	for i, t := range s.Tasks {
		if slices.ContainsFunc(t.Actions, func(a Action) bool { return a.State != WorkflowStateSuccess }) {
			return i
		}
	}
	return len(s.Tasks)
}

// workflowStatusToV2 derives a v1alpha2 status from a v1alpha1 one: every task before the current one
// has succeeded, the current one is in the state of the workflow, and the ones after it are pending.
func workflowStatusToV2(s WorkflowStatus) v1alpha2.WorkflowStatus {
	d := v1alpha2.WorkflowStatus{}
	if s.GlobalExecutionStop != nil && s.GlobalTimeout > 0 {
		// The deadline stays what it was: the start is the stop less the timeout.
		d.StartTime = &metav1.Time{Time: s.GlobalExecutionStop.Add(-time.Duration(s.GlobalTimeout) * time.Second)}
	}
	cur := currentTask(s)
	if cur >= len(s.Tasks) && len(s.Tasks) > 0 && s.State != WorkflowStateSuccess {
		cur = len(s.Tasks) - 1
	}
	at := StateToV1Alpha2(s.State)
	if s.State == "" {
		at = v1alpha2.WorkflowTaskStatePending
	}
	for j, t := range s.Tasks {
		ts := v1alpha2.WorkflowTaskStatus{Name: t.Name, ID: types.UID(t.ID), AgentID: t.AgentID, State: v1alpha2.WorkflowTaskStatePending}
		switch {
		case s.State == WorkflowStateSuccess || j < cur:
			ts.State = v1alpha2.WorkflowTaskStateSucceeded
		case j == cur:
			ts.State = at
			if at == v1alpha2.WorkflowTaskStateFailed {
				ts.Reason = v1alpha2.ReasonActionFailed
				if s.State == WorkflowStateTimeout {
					ts.Reason = v1alpha2.ReasonTimedOut
				}
			}
		}
		for _, a := range t.Actions {
			as := ActionToV1Alpha2(a)
			as.Env = mergeEnv(t.Environment, a.Environment)
			as.Volumes = mergeVolumes(t.Volumes, a.Volumes)
			ts.Actions = append(ts.Actions, as)
		}
		if n := len(ts.Actions); n > 0 {
			ts.StartTime, ts.EndTime = ts.Actions[0].StartTime.DeepCopy(), ts.Actions[n-1].EndTime.DeepCopy()
		}
		d.Tasks = append(d.Tasks, ts)
	}

	// Netboot flags become times, and the Jobs the boot started belong to the task that booted: the
	// first. v1alpha1 recorded when it toggled netboot only in the AllowNetbootTrue/False conditions.
	b := s.BootOptions
	if len(d.Tasks) > 0 && (b.AllowNetboot.ToggledTrue || b.AllowNetboot.ToggledFalse || len(b.Jobs) > 0) {
		boot := &v1alpha2.BootStatus{}
		if b.AllowNetboot.ToggledTrue {
			boot.NetbootEnabledTime = conditionTime(s.Conditions, ToggleAllowNetbootTrue)
		}
		if b.AllowNetboot.ToggledFalse {
			boot.NetbootDisabledTime = conditionTime(s.Conditions, ToggleAllowNetbootFalse)
		}
		if b.Jobs != nil {
			boot.Jobs = map[string]v1alpha2.JobStatus{}
			for k, j := range b.Jobs {
				boot.Jobs[k] = v1alpha2.JobStatus{UID: j.UID, Complete: j.Complete, ExistingJobDeleted: j.ExistingJobDeleted}
			}
		}
		d.Tasks[0].Boot = boot
	}

	when := statusTime(s)
	if c := succeededCondition(s, when); c != nil {
		d.Conditions = append(d.Conditions, *c)
	}
	for _, c := range s.Conditions {
		// The other conditions describe what v1alpha2 reports in the task states and boot status.
		if c.Type != TemplateRenderedSuccess {
			continue
		}
		cond := metav1.Condition{Type: string(c.Type), Status: c.Status, Reason: convert.OrDefault(c.Reason, "Unknown"), Message: c.Message, LastTransitionTime: when}
		if c.Time != nil {
			cond.LastTransitionTime = *c.Time
		}
		d.Conditions = append(d.Conditions, cond)
	}
	return d
}

// conditionTime returns the time of a v1alpha1 condition, or epoch when it has none.
func conditionTime(conds []WorkflowCondition, t WorkflowConditionType) *metav1.Time {
	for _, c := range conds {
		if c.Type == t && c.Time != nil {
			return c.Time.DeepCopy()
		}
	}
	return convert.Ptr(epoch)
}

// statusTime is the time a status that has no times of its own is given: the latest of its
// conditions, else epoch.
func statusTime(s WorkflowStatus) metav1.Time {
	t := epoch
	for _, c := range s.Conditions {
		if c.Time != nil && c.Time.After(t.Time) {
			t = *c.Time
		}
	}
	return t
}

// succeededCondition derives the Succeeded condition from a v1alpha1 state; a status with no state
// has none.
func succeededCondition(s WorkflowStatus, when metav1.Time) *metav1.Condition {
	c := &metav1.Condition{Type: v1alpha2.WorkflowConditionSucceeded, LastTransitionTime: when}
	switch s.State {
	case "":
		return nil
	case WorkflowStateSuccess:
		c.Status, c.Reason = metav1.ConditionTrue, v1alpha2.ReasonSucceeded
	case WorkflowStateFailed:
		c.Status, c.Reason = metav1.ConditionFalse, v1alpha2.ReasonActionFailed
		for _, bc := range s.Conditions {
			if bc.Status == metav1.ConditionTrue && (bc.Type == BootJobFailed || bc.Type == BootJobSetupFailed) {
				c.Reason = v1alpha2.ReasonBootFailed
			}
		}
	case WorkflowStateTimeout:
		c.Status, c.Reason = metav1.ConditionFalse, v1alpha2.ReasonTimedOut
	case WorkflowStateRunning, WorkflowStatePost:
		c.Status, c.Reason = metav1.ConditionUnknown, v1alpha2.ReasonRunning
	default:
		c.Status, c.Reason = metav1.ConditionUnknown, v1alpha2.ReasonPending
	}
	return c
}

// workflowStatusToV1 derives a v1alpha1 status from a v1alpha2 one. timeout is the Workflow's
// spec.timeoutSeconds, which v1alpha1 had in its status. A Task's environment is merged into its
// actions in v1alpha2, so it is not in the v1alpha1 task; v1alpha1 clients do not drive execution.
func workflowStatusToV1(s v1alpha2.WorkflowStatus, timeout *int64) WorkflowStatus {
	d := WorkflowStatus{GlobalTimeout: convert.Deref(timeout)}
	if s.StartTime != nil && convert.Deref(timeout) > 0 {
		d.GlobalExecutionStop = &metav1.Time{Time: s.StartTime.Add(time.Duration(*timeout) * time.Second)}
	}

	cur := -1
	for i, t := range s.Tasks {
		if t.State != v1alpha2.WorkflowTaskStateSucceeded {
			cur = i
			break
		}
	}
	if cur < 0 && len(s.Tasks) > 0 {
		cur = len(s.Tasks) - 1
	}
	if cur >= 0 {
		t := s.Tasks[cur]
		d.AgentID = t.AgentID
		d.State = StateToV1Alpha1(t.State)
		d.CurrentState = &CurrentState{AgentID: t.AgentID, TaskID: string(t.ID), TaskName: t.Name}
		ai := slices.IndexFunc(t.Actions, func(a v1alpha2.ActionStatus) bool { return a.State != v1alpha2.ActionStateSucceeded })
		if ai < 0 {
			ai = len(t.Actions) - 1
		}
		if ai >= 0 {
			a := t.Actions[ai]
			d.CurrentState.ActionID, d.CurrentState.ActionName, d.CurrentState.State = string(a.ID), a.Name, actionStateToV1(a.State)
		}
		if d.CurrentState.State == "" {
			d.CurrentState.State = d.State
		}
	}
	// The workflow's own verdict wins over the tasks.
	for _, c := range s.Conditions {
		if c.Type != v1alpha2.WorkflowConditionSucceeded {
			continue
		}
		switch {
		case c.Status == metav1.ConditionTrue:
			d.State = WorkflowStateSuccess
		case c.Status == metav1.ConditionFalse && c.Reason == v1alpha2.ReasonTimedOut:
			d.State = WorkflowStateTimeout
		case c.Status == metav1.ConditionFalse:
			d.State = WorkflowStateFailed
		}
	}

	for _, t := range s.Tasks {
		vt := Task{ID: string(t.ID), Name: t.Name, AgentID: t.AgentID}
		for _, a := range t.Actions {
			vt.Actions = append(vt.Actions, actionToV1(a))
		}
		d.Tasks = append(d.Tasks, vt)
		if b := t.Boot; b != nil {
			d.BootOptions.AllowNetboot.ToggledTrue = d.BootOptions.AllowNetboot.ToggledTrue || b.NetbootEnabledTime != nil
			d.BootOptions.AllowNetboot.ToggledFalse = d.BootOptions.AllowNetboot.ToggledFalse || b.NetbootDisabledTime != nil
			for k, j := range b.Jobs {
				if d.BootOptions.Jobs == nil {
					d.BootOptions.Jobs = map[string]JobStatus{}
				}
				d.BootOptions.Jobs[k] = JobStatus{UID: j.UID, Complete: j.Complete, ExistingJobDeleted: j.ExistingJobDeleted}
			}
		}
	}

	for _, c := range s.Conditions {
		switch c.Type {
		case v1alpha2.WorkflowConditionSucceeded, v1alpha2.WorkflowConditionDisabled:
			continue
		}
		t := c.LastTransitionTime
		d.Conditions = append(d.Conditions, WorkflowCondition{
			Type: WorkflowConditionType(c.Type), Status: c.Status, Reason: c.Reason, Message: c.Message, Time: &t,
		})
		if c.Type == v1alpha2.TemplateRenderedSuccess {
			d.TemplateRendering = TemplateRenderingFailed
			if c.Status == metav1.ConditionTrue {
				d.TemplateRendering = TemplateRenderingSuccessful
			}
		}
	}
	return d
}

func mergeEnv(task, action map[string]string) map[string]string {
	if len(task) == 0 && len(action) == 0 {
		return nil
	}
	out := maps.Clone(task)
	if out == nil {
		out = map[string]string{}
	}
	maps.Copy(out, action)
	return out
}

func mergeVolumes(task, action []string) []v1alpha2.Volume {
	return toVolumes(append(slices.Clone(task), action...))
}

// actionStateToV2 returns the v1alpha2 state of a v1alpha1 action state.
func actionStateToV2(s WorkflowState) v1alpha2.ActionState {
	switch s {
	case WorkflowStateRunning:
		return v1alpha2.ActionStateRunning
	case WorkflowStateSuccess:
		return v1alpha2.ActionStateSucceeded
	case WorkflowStateFailed, WorkflowStateTimeout:
		return v1alpha2.ActionStateFailed
	case WorkflowStatePreparing, WorkflowStatePending, WorkflowStatePost:
		return v1alpha2.ActionStatePending
	}
	return v1alpha2.ActionStatePending
}

// actionStateToV1 returns the v1alpha1 state of a v1alpha2 action state.
func actionStateToV1(s v1alpha2.ActionState) WorkflowState {
	switch s {
	case v1alpha2.ActionStateRunning:
		return WorkflowStateRunning
	case v1alpha2.ActionStateSucceeded:
		return WorkflowStateSuccess
	case v1alpha2.ActionStateFailed:
		return WorkflowStateFailed
	case v1alpha2.ActionStatePending:
		return WorkflowStatePending
	}
	return ""
}

// ActionToV1Alpha2 converts a rendered v1alpha1 Action, as found in a v1alpha1
// Workflow's status, to its v1alpha2 form.
func ActionToV1Alpha2(a Action) v1alpha2.ActionStatus {
	out := v1alpha2.ActionStatus{
		Action: v1alpha2.Action{
			Name:    a.Name,
			Image:   a.Image,
			Env:     maps.Clone(a.Environment),
			Volumes: toVolumes(a.Volumes),
		},
		ID: types.UID(a.ID), State: actionStateToV2(a.State),
		StartTime: a.ExecutionStart.DeepCopy(), EndTime: a.ExecutionStop.DeepCopy(),
		Message: a.Message,
	}
	if a.State == WorkflowStateTimeout {
		out.Reason = v1alpha2.ReasonTimedOut
	}
	// v1alpha1 command is the entrypoint followed by its arguments.
	if len(a.Command) > 0 {
		out.Command = a.Command[0]
		out.Args = slices.Clone(a.Command[1:])
	}
	if a.Timeout > 0 {
		out.TimeoutSeconds = convert.Ptr(a.Timeout)
	}
	if a.Namespaces != nil {
		out.Namespaces = v1alpha2.Namespaces{Network: a.Namespaces.Network, PID: a.Namespaces.PID}
	}
	if out.Namespaces.PID == "" {
		out.Namespaces.PID = a.Pid
	}
	return out
}

func actionToV1(a v1alpha2.ActionStatus) Action {
	out := Action{
		ID: string(a.ID), Name: a.Name, Image: a.Image,
		Timeout:        convert.Deref(a.TimeoutSeconds),
		Volumes:        fromVolumes(a.Volumes),
		Environment:    maps.Clone(a.Env),
		State:          actionStateToV1(a.State),
		ExecutionStart: a.StartTime.DeepCopy(), ExecutionStop: a.EndTime.DeepCopy(),
		Message: a.Message,
	}
	if a.State == v1alpha2.ActionStateFailed && a.Reason == v1alpha2.ReasonTimedOut {
		out.State = WorkflowStateTimeout
	}
	if a.StartTime != nil && a.EndTime != nil {
		out.ExecutionDuration = fmt.Sprint(a.EndTime.Sub(a.StartTime.Time))
	}
	if a.Command != "" {
		out.Command = append([]string{a.Command}, a.Args...)
	} else if len(a.Args) > 0 {
		out.Command = slices.Clone(a.Args)
	}
	if a.Namespaces.Network != "" || a.Namespaces.PID != "" {
		out.Namespaces = &ActionNamespaces{Network: a.Namespaces.Network, PID: a.Namespaces.PID}
	}
	return out
}

func toVolumes(in []string) []v1alpha2.Volume {
	var out []v1alpha2.Volume
	for _, v := range in {
		out = append(out, v1alpha2.Volume(v))
	}
	return out
}

func fromVolumes(in []v1alpha2.Volume) []string {
	var out []string
	for _, v := range in {
		out = append(out, string(v))
	}
	return out
}
