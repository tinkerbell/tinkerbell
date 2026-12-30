package workflow

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/oklog/ulid/v2"
	v1alpha1 "github.com/tinkerbell/tinkerbell/api/v1alpha1/tinkerbell"
	v1alpha2 "github.com/tinkerbell/tinkerbell/api/v1alpha2/tinkerbell"
	bmcv1alpha2 "github.com/tinkerbell/tinkerbell/api/v1alpha2/tinkerbell/bmc"
	"github.com/tinkerbell/tinkerbell/pkg/journal"
	"github.com/tinkerbell/tinkerbell/tink/internal/engine"
	"k8s.io/apimachinery/pkg/api/equality"
	kerrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	ctrlclient "sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

const (
	// templateDataReferences is the key used to access the Hardware references in the template data.
	// This is lowercase as it is new and follows the all lowercase convention used when referencing
	// fields in the reference object.
	templateDataReferences = "references"
	// templateDataHardware is the key used to access the Hardware data in the template data.
	templateDataHardware = "hardware"
	// templateDataHardwareLegacy is the key used to access the Hardware data in the template data.
	// This is Title cased as it was the original convention used in the template data and is
	// used for backwards compatibility.
	//
	// Deprecated: use templateDataHardware instead. This key will be removed in a future release.
	templateDataHardwareLegacy = "Hardware"
	// templateDataWorkflow and templateDataTask are the keys under which a Task's
	// templates see the Workflow running it and the Task itself.
	templateDataWorkflow = "workflow"
	templateDataTask     = "task"

	// annotationGlobalTimeout holds the global_timeout, in seconds, of the Template a Workflow
	// created through v1alpha1 runs. Its spec cannot hold it, and cannot change.
	annotationGlobalTimeout = "tinkerbell.org/v1alpha1-global-timeout"

	// renderRetry is how soon a Workflow whose Tasks could not render tries again: what they
	// need, a Task or a reference, may only be missing for now.
	renderRetry = 10 * time.Second

	// hardwareHoldRequeue is how soon a Workflow held by its Hardware's spec.workflows.disabled looks
	// again, in case the event that changed the flag was missed.
	hardwareHoldRequeue = 30 * time.Second
)

// backend renders Hardware and resolves references, as the kube backend does.
type backend interface {
	// RenderedHardwareV1Alpha1 returns the v1alpha1 rendering of a Hardware, for
	// Workflows run in v1alpha1 compatibility mode.
	RenderedHardwareV1Alpha1(ctx context.Context, hw *v1alpha1.Hardware) (*v1alpha1.Hardware, error)
	RenderedHardware(ctx context.Context, hw *v1alpha2.Hardware) (*v1alpha2.Hardware, error)
	ResolveReferencesFor(ctx context.Context, src types.NamespacedName, refs map[string]v1alpha2.Reference) (map[string]any, error)
}

// Reconciler is a type for managing Workflows.
type Reconciler struct {
	client     ctrlclient.Client
	nowFunc    func() time.Time
	references backend
}

// TODO(jacobweinstock): add functional arguments to the signature.
func NewReconciler(client ctrlclient.Client, references backend) *Reconciler {
	return &Reconciler{
		client:     client,
		nowFunc:    time.Now,
		references: references,
	}
}

func (r *Reconciler) SetupWithManager(mgr manager.Manager, opts controller.Options) error {
	return ctrl.
		NewControllerManagedBy(mgr).
		WithOptions(opts).
		For(&v1alpha2.Workflow{}).
		// A Workflow held by Hardware whose spec.workflows.disabled changes is released, or held, right away.
		Watches(&v1alpha2.Hardware{}, handler.EnqueueRequestsFromMapFunc(r.hardwareWorkflowsOf), builder.WithPredicates(predicate.Funcs{
			CreateFunc:  func(event.CreateEvent) bool { return false },
			DeleteFunc:  func(event.DeleteEvent) bool { return false },
			UpdateFunc:  hardwareDisabledChanged,
			GenericFunc: func(event.GenericEvent) bool { return false },
		})).
		// A Workflow is the controller owner of the bmc Jobs it creates: a change in a Job's status
		// (Completed, Failed) reconciles the Workflow right away instead of on its next requeue.
		Owns(&bmcv1alpha2.Job{}).
		Complete(r)
}

// state is the Workflow the boot operations of one task work on.
type state struct {
	client   ctrlclient.Client
	workflow *v1alpha2.Workflow
	// holder is the status task whose boot state (its Jobs and netboot times) the operations work on.
	holder int
	now    func() time.Time
	// render returns the Workflow with its templates rendered for status task j,
	// for boot options that are templated.
	render func(ctx context.Context, j int) (*v1alpha2.Workflow, error)
}

func (r *Reconciler) newState(wf *v1alpha2.Workflow) *state {
	return &state{
		client:   r.client,
		workflow: wf,
		now:      r.nowFunc,
		render: func(ctx context.Context, j int) (*v1alpha2.Workflow, error) {
			return r.renderedWorkflowFor(ctx, wf, j)
		},
	}
}

// clock returns the current time.
func (s *state) clock() metav1.Time {
	if s.now == nil {
		return metav1.Now()
	}
	return metav1.NewTime(s.now())
}

// bootStatus returns the boot status of the status task holding the state of the boot. It is nil when
// there is none and create is false.
func (s *state) bootStatus(create bool) *v1alpha2.BootStatus {
	if s.holder < 0 || s.holder >= len(s.workflow.Status.Tasks) {
		if create {
			// Nothing to hold it: a scratch status, so that callers need not check.
			return &v1alpha2.BootStatus{}
		}
		return nil
	}
	t := &s.workflow.Status.Tasks[s.holder]
	if t.Boot == nil && create {
		t.Boot = &v1alpha2.BootStatus{}
	}
	return t.Boot
}

// +kubebuilder:rbac:groups=tinkerbell.org,resources=hardware;hardware/status,verbs=get;list;watch;update;patch
// +kubebuilder:rbac:groups=tinkerbell.org,resources=templates;templates/status,verbs=get;list;watch;update;patch
// +kubebuilder:rbac:groups=tinkerbell.org,resources=tasks,verbs=get;list;watch;create;update;delete
// +kubebuilder:rbac:groups=tinkerbell.org,resources=workflows;workflows/status,verbs=get;list;watch;update;patch;delete
// +kubebuilder:rbac:groups=bmc.tinkerbell.org,resources=job;job/status,verbs=get;list;watch;delete;create

// Reconcile handles Workflow objects. This includes Task rendering, optional Hardware netboot
// toggling, and optional Hardware one-time netbooting, ISO booting and custom boot operations.
func (r *Reconciler) Reconcile(ctx context.Context, req reconcile.Request) (reconcile.Result, error) {
	ctx = journal.New(ctx)
	logger := ctrl.LoggerFrom(ctx)
	defer func() {
		logger.V(1).Info("Reconcile code flow journal", "journal", journal.Journal(ctx))
	}()
	logger.Info("Reconcile")
	journal.Log(ctx, "starting reconcile")

	stored := &v1alpha2.Workflow{}
	if err := r.client.Get(ctx, req.NamespacedName, stored); err != nil {
		if kerrors.IsNotFound(err) {
			return reconcile.Result{}, nil
		}
		return reconcile.Result{}, err
	}

	if !stored.DeletionTimestamp.IsZero() {
		return reconcile.Result{}, nil
	}
	if engine.Finished(stored) {
		journal.Log(ctx, "controller will not trigger another reconcile", "workflow", "finished")
		return reconcile.Result{}, nil
	}

	wf := stored.DeepCopy()
	result, err := r.step(ctx, wf)
	// A step that annotated the Workflow moved its resourceVersion on; the status patch tests the new one.
	stored.ResourceVersion, stored.Annotations = wf.ResourceVersion, wf.Annotations
	return result, errors.Join(err, mergePatchStatus(ctx, r.client, stored, wf))
}

// step moves wf one step on, in wf: it holds a Workflow that must not start, renders its Tasks, enforces
// its timeouts and runs the boot operations of its current task. Any patching of the workflow object in
// a cluster is left up to the caller.
func (r *Reconciler) step(ctx context.Context, wf *v1alpha2.Workflow) (reconcile.Result, error) {
	now := metav1.NewTime(r.nowFunc())

	if !engine.Started(wf) {
		if result, held, err := r.holdIfDisabled(ctx, wf, now); held || err != nil {
			return result, err
		}
		releaseDisabled(wf, now)
	}

	if result, stop, err := r.ensureRendered(ctx, wf, now); stop {
		return result, err
	}

	var result reconcile.Result
	if stop, after := r.timeouts(ctx, wf, now); stop {
		return reconcile.Result{}, nil
	} else if after > 0 {
		result.RequeueAfter = after
	}

	res, err := r.drive(ctx, wf, now)
	if res.RequeueAfter > 0 && (result.RequeueAfter == 0 || res.RequeueAfter < result.RequeueAfter) {
		result.RequeueAfter = res.RequeueAfter
	}
	result.Requeue = result.Requeue || res.Requeue //nolint:staticcheck // SA1019: Requeue keeps rate-limited backoff; RequeueAfter would change behavior.
	return result, err
}

// holdIfDisabled holds wf, which has not started, when its tinkerbell.org/disabled annotation or a
// Hardware its Tasks target says so. The annotation's reason wins when both do.
func (r *Reconciler) holdIfDisabled(ctx context.Context, wf *v1alpha2.Workflow, now metav1.Time) (reconcile.Result, bool, error) {
	if reason, held := engine.Disabled(wf); held {
		journal.Log(ctx, "workflow disabled")
		r.hold(ctx, wf, reason, now)
		return reconcile.Result{}, true, nil
	}
	name, err := r.hardwareWorkflowsDisabled(ctx, wf)
	if err != nil || name == "" {
		return reconcile.Result{}, false, err
	}
	journal.Log(ctx, "workflow held by its Hardware", "hardware", name)
	r.hold(ctx, wf, fmt.Sprintf("Hardware %s has spec.workflows.disabled", name), now)
	// The Hardware watch releases it; the requeue covers a missed event.
	return reconcile.Result{RequeueAfter: hardwareHoldRequeue}, true, nil
}

// hold keeps wf from starting, with the reason its tinkerbell.org/disabled annotation gives. Its tasks
// are listed, so that the Agents they wait for are known, but nothing is rendered or run.
func (r *Reconciler) hold(ctx context.Context, wf *v1alpha2.Workflow, reason string, now metav1.Time) {
	if !engine.Compat(wf) {
		r.skeleton(ctx, wf)
	}
	if apimeta.FindStatusCondition(wf.Status.Conditions, v1alpha2.WorkflowConditionSucceeded) == nil {
		engine.SetSucceeded(wf, metav1.ConditionUnknown, v1alpha2.ReasonPending, "", now)
	}
	apimeta.SetStatusCondition(&wf.Status.Conditions, metav1.Condition{
		Type:               v1alpha2.WorkflowConditionDisabled,
		Status:             metav1.ConditionTrue,
		Reason:             v1alpha2.ReasonDisabled,
		Message:            reason,
		ObservedGeneration: wf.Generation,
		LastTransitionTime: now,
	})
}

// releaseDisabled records that wf, which was disabled, is not any more.
func releaseDisabled(wf *v1alpha2.Workflow, now metav1.Time) {
	if !apimeta.IsStatusConditionTrue(wf.Status.Conditions, v1alpha2.WorkflowConditionDisabled) {
		return
	}
	apimeta.SetStatusCondition(&wf.Status.Conditions, metav1.Condition{
		Type:               v1alpha2.WorkflowConditionDisabled,
		Status:             metav1.ConditionFalse,
		Reason:             "Enabled",
		Message:            "neither the tinkerbell.org/disabled annotation nor a Hardware's spec.workflows.disabled holds the Workflow",
		ObservedGeneration: wf.Generation,
		LastTransitionTime: now,
	})
}

// skeleton lists the tasks of a native Workflow in its status, if it does not yet: pending, with
// an ID and, when it is known, the Agent that runs it, but no actions. It leaves the tasks it has.
func (r *Reconciler) skeleton(ctx context.Context, wf *v1alpha2.Workflow) {
	for i, t := range wf.Spec.Tasks {
		j := statusIndex(wf, t.Name)
		if j < 0 {
			wf.Status.Tasks = append(wf.Status.Tasks, v1alpha2.WorkflowTaskStatus{
				Name:  t.Name,
				ID:    types.UID(ulid.Make().String()),
				State: v1alpha2.WorkflowTaskStatePending,
			})
			j = len(wf.Status.Tasks) - 1
		}
		if st := &wf.Status.Tasks[j]; st.AgentID == "" && t.TaskRef != nil {
			st.AgentID = r.agentOf(ctx, wf, i)
		}
	}
}

// statusIndex returns the index of the status task of a name, or -1.
func statusIndex(wf *v1alpha2.Workflow, name string) int {
	for j := range wf.Status.Tasks {
		if wf.Status.Tasks[j].Name == name {
			return j
		}
	}
	return -1
}

// agentOf returns the ID of the Agent that runs spec task i: the Workflow's own Agent it names, or
// the Agent of its Hardware. It is empty when the Hardware is missing or has no Agent.
func (r *Reconciler) agentOf(ctx context.Context, wf *v1alpha2.Workflow, i int) string {
	target := wf.Spec.Tasks[i].Target
	if target.AgentID != "" {
		return target.AgentID
	}
	if target.HardwareRef == nil {
		return ""
	}
	hw := &v1alpha2.Hardware{}
	if err := r.client.Get(ctx, ctrlclient.ObjectKey{Name: target.HardwareRef.Name, Namespace: wf.Namespace}, hw); err != nil {
		return ""
	}
	if hw.Spec.Agent == nil {
		return ""
	}
	return hw.Spec.Agent.ID
}

// ensureRendered renders the tasks of wf that are rendered when it is created. It reports whether the
// reconcile must stop there: a task cannot render, so nothing may run.
func (r *Reconciler) ensureRendered(ctx context.Context, wf *v1alpha2.Workflow, now metav1.Time) (reconcile.Result, bool, error) {
	logger := ctrl.LoggerFrom(ctx)
	if engine.Compat(wf) {
		if len(wf.Status.Tasks) > 0 {
			return reconcile.Result{}, false, nil
		}
		if err := r.renderCompat(ctx, logger, wf, now); err != nil {
			return reconcile.Result{}, true, err
		}
		return reconcile.Result{}, false, nil
	}

	r.skeleton(ctx, wf)
	var todo []int
	for i, t := range wf.Spec.Tasks {
		st := &wf.Status.Tasks[statusIndex(wf, t.Name)]
		if t.TaskRef != nil && t.RenderPolicy != v1alpha2.RenderPolicyOnCheckIn && st.State == v1alpha2.WorkflowTaskStatePending && len(st.Actions) == 0 {
			todo = append(todo, i)
		}
	}
	engine.SetSucceededIfUnset(wf, now)
	if len(todo) == 0 {
		return reconcile.Result{}, false, nil
	}

	rendered, err := r.renderTasks(ctx, wf, todo)
	if err != nil {
		journal.Log(ctx, "error rendering tasks", "error", err)
		logger.Info("rendering tasks failed, trying again", "error", err.Error())
		engine.SetRenderFailed(wf, err.Error(), now)
		return reconcile.Result{RequeueAfter: renderRetry}, true, nil
	}
	for k, i := range todo {
		st := &wf.Status.Tasks[statusIndex(wf, wf.Spec.Tasks[i].Name)]
		st.AgentID = rendered[k].agentID
		if rendered[k].agentID == "" {
			st.AgentID = r.agentOf(ctx, wf, i)
		}
		r.setActions(st, rendered[k].actions, now)
	}
	engine.SetRenderSucceeded(wf, now)
	return reconcile.Result{}, false, nil
}

// setActions records the rendered actions of a task. A task with nothing to run succeeds.
func (r *Reconciler) setActions(st *v1alpha2.WorkflowTaskStatus, actions []v1alpha2.ActionStatus, now metav1.Time) {
	st.Actions = actions
	if len(actions) > 0 {
		return
	}
	st.State, st.Reason = v1alpha2.WorkflowTaskStateSucceeded, engine.ReasonSkipped
	st.Message = "all the Actions of the Task were skipped"
	st.EndTime = now.DeepCopy()
}

// drive runs the boot operations of the current task, and moves the task along when they are done.
func (r *Reconciler) drive(ctx context.Context, wf *v1alpha2.Workflow, now metav1.Time) (reconcile.Result, error) {
	j, _, ok := engine.Current(wf)
	if !ok {
		engine.Activate(wf, now)
		return reconcile.Result{}, nil
	}
	if st := &wf.Status.Tasks[j]; st.AgentID == "" && !engine.BootOnly(wf, j) {
		if i := engine.SpecIndex(wf, j); i >= 0 {
			st.AgentID = r.agentOf(ctx, wf, i)
		}
	}
	if wf.Status.Tasks[j].State == v1alpha2.WorkflowTaskStatePending {
		engine.Activate(wf, now)
		if j, _, ok = engine.Current(wf); !ok {
			return reconcile.Result{}, nil
		}
	}

	s := r.newState(wf)
	st := &wf.Status.Tasks[j]
	switch st.State {
	case v1alpha2.WorkflowTaskStatePreparing:
		journal.Log(ctx, "preparing task", "task", st.Name)
		res, err := s.prepareTask(ctx, j)
		return res, r.bootFailed(wf, j, err, now)
	case v1alpha2.WorkflowTaskStateFinishing:
		journal.Log(ctx, "finishing task", "task", st.Name)
		res, err := s.finishTask(ctx, j)
		return res, r.bootFailed(wf, j, err, now)
	case v1alpha2.WorkflowTaskStateRunning:
		// A Task rendered when its Agent checks in has no actions until it does.
		if len(st.Actions) == 0 && !engine.BootOnly(wf, j) {
			return r.renderCheckIn(ctx, wf, j, now)
		}
	case v1alpha2.WorkflowTaskStateFailed:
		// The Workflow fails with its task.
		if !engine.Finished(wf) {
			engine.FailTask(wf, j, -1, st.Reason, st.Message, now)
		}
	case v1alpha2.WorkflowTaskStatePending, v1alpha2.WorkflowTaskStateWaitingForAgent, v1alpha2.WorkflowTaskStateSucceeded:
		// Nothing to do until an Agent acts.
	}
	return reconcile.Result{}, nil
}

// bootFailed fails status task j, and with it the Workflow, when its boot operations returned err. It
// returns err.
func (r *Reconciler) bootFailed(wf *v1alpha2.Workflow, j int, err error, now metav1.Time) error {
	if err != nil {
		engine.FailTask(wf, j, -1, v1alpha2.ReasonBootFailed, err.Error(), now)
	}
	return err
}

// renderCheckIn renders task j, whose Agent checked in.
func (r *Reconciler) renderCheckIn(ctx context.Context, wf *v1alpha2.Workflow, j int, now metav1.Time) (reconcile.Result, error) {
	i := engine.SpecIndex(wf, j)
	if i < 0 || wf.Spec.Tasks[i].TaskRef == nil {
		return reconcile.Result{}, nil
	}
	rendered, err := r.renderTasks(ctx, wf, []int{i})
	if err != nil {
		ctrl.LoggerFrom(ctx).Info("rendering task failed, trying again", "error", err.Error())
		engine.SetRenderFailed(wf, err.Error(), now)
		return reconcile.Result{RequeueAfter: renderRetry}, nil
	}
	st := &wf.Status.Tasks[j]
	if rendered[0].agentID != "" {
		st.AgentID = rendered[0].agentID
	}
	r.setActions(st, rendered[0].actions, now)
	engine.SetRenderSucceeded(wf, now)
	if st.State == v1alpha2.WorkflowTaskStateSucceeded {
		engine.Activate(wf, now)
	}
	return reconcile.Result{}, nil
}

// timeouts enforces the timeouts of the Workflow and of its current task. It reports whether the
// Workflow failed, or else how long until the nearest timeout.
func (r *Reconciler) timeouts(ctx context.Context, wf *v1alpha2.Workflow, now metav1.Time) (bool, time.Duration) {
	var after time.Duration
	if secs := workflowTimeout(wf); secs > 0 {
		if start := clockStart(wf); start != nil {
			deadline := start.Add(time.Duration(secs) * time.Second)
			// The deadline itself counts as past it: the requeue for the deadline can run at that very
			// instant, and with nothing left to wait for there is no requeue after it.
			if !now.Time.Before(deadline) {
				journal.Log(ctx, "workflow timeout reached")
				timedOut(wf, fmt.Sprintf("workflow timed out after %ds", secs), now)
				return true, 0
			}
			after = deadline.Sub(now.Time)
		}
	}

	j, _, ok := engine.Current(wf)
	if !ok || engine.Compat(wf) {
		return false, after
	}
	st := &wf.Status.Tasks[j]
	i := engine.SpecIndex(wf, j)
	if i < 0 || st.StartTime == nil || st.State == v1alpha2.WorkflowTaskStateFailed {
		return false, after
	}
	secs := pointerToValue(wf.Spec.Tasks[i].TimeoutSeconds)
	if secs <= 0 {
		return false, after
	}
	deadline := st.StartTime.Add(time.Duration(secs) * time.Second)
	if !now.Time.Before(deadline) {
		journal.Log(ctx, "task timeout reached")
		timedOut(wf, fmt.Sprintf("task %s timed out after %ds", st.Name, secs), now)
		return true, 0
	}
	if d := deadline.Sub(now.Time); after == 0 || d < after {
		after = d
	}
	return false, after
}

// timedOut fails the current task of wf, and wf, as timed out.
func timedOut(wf *v1alpha2.Workflow, message string, now metav1.Time) {
	j, a, ok := engine.Current(wf)
	if !ok {
		engine.SetSucceeded(wf, metav1.ConditionFalse, v1alpha2.ReasonTimedOut, message, now)
		return
	}
	engine.FailTask(wf, j, a, v1alpha2.ReasonTimedOut, message, now)
}

// workflowTimeout returns the Workflow's timeout in seconds, 0 for none. A Workflow created through
// v1alpha1 has the global_timeout of its Template.
func workflowTimeout(wf *v1alpha2.Workflow) int64 {
	if t := pointerToValue(wf.Spec.TimeoutSeconds); t > 0 {
		return t
	}
	var secs int64
	if _, err := fmt.Sscanf(wf.Annotations[annotationGlobalTimeout], "%d", &secs); err == nil && secs > 0 && engine.Compat(wf) {
		return secs
	}
	return 0
}

// clockStart returns when the Workflow's timeout starts counting: when it started, or, while it cannot
// render, when it was created, so that a Workflow that never renders fails in the end.
func clockStart(wf *v1alpha2.Workflow) *metav1.Time {
	if wf.Status.StartTime != nil {
		return wf.Status.StartTime
	}
	if engine.CannotRender(wf) && !wf.CreationTimestamp.IsZero() {
		return &wf.CreationTimestamp
	}
	return nil
}

// mergePatchStatus merges an updated Workflow with an original Workflow and patches the Status object via the client (cc).
func mergePatchStatus(ctx context.Context, cc ctrlclient.Client, original, updated *v1alpha2.Workflow) error {
	// Patch any changes, regardless of errors
	if !equality.Semantic.DeepEqual(updated.Status, original.Status) {
		journal.Log(ctx, "patching status")
		patch := ctrlclient.MergeFromWithOptions(original, ctrlclient.MergeFromWithOptimisticLock{})
		if err := cc.Status().Patch(ctx, updated, patch); err != nil {
			return fmt.Errorf("error patching status of workflow: %s, error: %w", updated.Name, err)
		}
	}
	return nil
}

// templateHardwareData defines the data exposed for a Hardware instance to a Template.
type templateHardwareData struct {
	Disks      []string
	Interfaces []v1alpha1.Interface
	UserData   string
	Metadata   v1alpha1.HardwareMetadata
	VendorData string
}

// toTemplateHardwareData converts a Hardware instance of templateHardwareData for use in template
// rendering.
func toTemplateHardwareData(hardware v1alpha1.Hardware) templateHardwareData {
	var contract templateHardwareData
	for _, disk := range hardware.Spec.Disks {
		contract.Disks = append(contract.Disks, disk.Device)
	}
	if len(hardware.Spec.Interfaces) > 0 {
		contract.Interfaces = hardware.Spec.Interfaces
	}
	if hardware.Spec.UserData != nil {
		contract.UserData = pointerToValue(hardware.Spec.UserData)
	}
	if hardware.Spec.Metadata != nil {
		contract.Metadata = *hardware.Spec.Metadata
	}
	if hardware.Spec.VendorData != nil {
		contract.VendorData = pointerToValue(hardware.Spec.VendorData)
	}
	return contract
}

func pointerToValue[V any](ptr *V) V {
	if ptr == nil {
		var zero V
		return zero
	}
	return *ptr
}
