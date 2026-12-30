package workflow

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/go-logr/logr"
	"github.com/oklog/ulid/v2"
	"github.com/tinkerbell/tinkerbell/api/conversion"
	v1alpha1 "github.com/tinkerbell/tinkerbell/api/v1alpha1/tinkerbell"
	v1alpha2 "github.com/tinkerbell/tinkerbell/api/v1alpha2/tinkerbell"
	"github.com/tinkerbell/tinkerbell/pkg/journal"
	"github.com/tinkerbell/tinkerbell/pkg/template/funcmap"
	"github.com/tinkerbell/tinkerbell/pkg/template/render"
	"github.com/tinkerbell/tinkerbell/tink/internal/engine"
	kerrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	ctrlclient "sigs.k8s.io/controller-runtime/pkg/client"
)

// renderCompat renders a Workflow created through v1alpha1, which names a Template. A Template that
// was translated to Tasks is replaced by them and deleted, and the Workflow then runs those Tasks (see
// renderReplacedTemplate). While the Template is there, the Workflow runs in v1alpha1 compatibility
// mode: its Template is rendered and parsed exactly as the v1alpha1 engine did, with the v1alpha1
// template data (.Hardware, .hardware as the v1alpha1 Hardware, the hardwareMap keys and .references).
// Either way the result is written as the tasks of the Workflow's status. A failure is recorded in the
// TemplateRenderedSuccess condition, and returned.
func (r *Reconciler) renderCompat(ctx context.Context, logger logr.Logger, wf *v1alpha2.Workflow, now metav1.Time) error {
	templateRef := wf.Annotations[conversion.AnnotationTemplate]
	tpl := &v1alpha1.Template{}
	if err := r.client.Get(ctx, ctrlclient.ObjectKey{Name: templateRef, Namespace: wf.Namespace}, tpl); err != nil {
		// No match: the Template CRD was removed, with every Template.
		if kerrors.IsNotFound(err) || meta.IsNoMatchError(err) {
			if replaced, rerr := r.renderReplacedTemplate(ctx, wf, templateRef, now); replaced || rerr != nil {
				return rerr
			}
			// Throw an error to raise awareness and take advantage of immediate requeue.
			logger.Error(err, "error getting Template object in processNewWorkflow function")
			journal.Log(ctx, "template not found")
			engine.SetRenderFailed(wf, "template not found", now)

			return fmt.Errorf(
				"no template found: name=%v; namespace=%v",
				templateRef,
				wf.Namespace,
			)
		}
		engine.SetRenderFailed(wf, err.Error(), now)
		return err
	}

	// v1alpha1 Workflows reference Hardware in their own namespace.
	var hardware v1alpha1.Hardware
	if len(wf.Spec.Tasks) > 0 && wf.Spec.Tasks[0].Target.HardwareRef != nil {
		ref := wf.Spec.Tasks[0].Target.HardwareRef
		hw := &v1alpha2.Hardware{}
		err := r.client.Get(ctx, ctrlclient.ObjectKey{Name: ref.Name, Namespace: wf.Namespace}, hw)
		if ctrlclient.IgnoreNotFound(err) != nil {
			logger.Error(err, "error getting Hardware object in processNewWorkflow function")
			journal.Log(ctx, "hardware not found")
			engine.SetRenderFailed(wf, fmt.Sprintf("error getting hardware: %v", err), now)
			return err
		}
		if kerrors.IsNotFound(err) {
			logger.Error(err, "hardware not found in processNewWorkflow function")
			journal.Log(ctx, "hardware not found")
			engine.SetRenderFailed(wf, fmt.Sprintf("hardware not found: %v", err), now)
			return fmt.Errorf(
				"hardware not found: name=%v; namespace=%v",
				ref.Name,
				wf.Namespace,
			)
		}
		if err := hardware.ConvertFrom(hw); err != nil {
			engine.SetRenderFailed(wf, fmt.Sprintf("error converting hardware to v1alpha1: %v", err), now)
			return fmt.Errorf("convert hardware to v1alpha1: %w", err)
		}
	}

	rendered, err := r.references.RenderedHardwareV1Alpha1(ctx, &hardware)
	if err != nil {
		journal.Log(ctx, "error getting rendered hardware")
		engine.SetRenderFailed(wf, fmt.Sprintf("error getting rendered hardware: %v", err), now)
		return err
	}
	hardware = *rendered

	data := map[string]any{}
	// A v1alpha1 Workflow's hardwareMap is its vars.
	for key, val := range wf.Spec.Vars {
		data[key] = val
	}
	contract := toTemplateHardwareData(hardware)
	// Not a JSON round trip: that turns integers into float64 and replaces non-UTF-8 bytes.
	hardwareData, err := runtime.DefaultUnstructuredConverter.ToUnstructured(&hardware)
	if err != nil {
		engine.SetRenderFailed(wf, fmt.Sprintf("error converting hardware template data: %v", err), now)
		return fmt.Errorf("convert hardware template data: %w", err)
	}
	data[templateDataHardware] = hardwareData
	data[templateDataHardwareLegacy] = contract
	refs := make(map[string]v1alpha2.Reference, len(hardware.Spec.References))
	for name, rf := range hardware.Spec.References {
		refs[name] = v1alpha2.Reference{Group: rf.Group, Name: rf.Name, Resource: rf.Resource, Version: rf.Version}
	}
	references, refErr := r.references.ResolveReferencesFor(ctx, types.NamespacedName{Namespace: hardware.Namespace, Name: hardware.Name}, refs)
	data[templateDataReferences] = references

	tinkWf, err := renderTemplateHardware(wf.Name, pointerToValue(tpl.Spec.Data), data)
	if err != nil {
		journal.Log(ctx, "error rendering template")
		engine.SetRenderFailed(wf, fmt.Sprintf("error rendering template: %v", errors.Join(refErr, err)), now)

		return err
	}

	// The Template's global_timeout cannot go in the spec, which can't change: the Workflow's
	// annotations hold it.
	if tinkWf.GlobalTimeout > 0 {
		if err := r.recordGlobalTimeout(ctx, wf, tinkWf.GlobalTimeout); err != nil {
			engine.SetRenderFailed(wf, fmt.Sprintf("error recording the global timeout: %v", err), now)
			return err
		}
	}

	// populate Task and Action data
	wf.Status.Tasks = YAMLToStatus(tinkWf).Tasks
	for j := range wf.Status.Tasks {
		if len(wf.Status.Tasks[j].Actions) == 0 {
			r.setActions(&wf.Status.Tasks[j], nil, now)
		}
	}
	engine.SetTemplateRenderSucceeded(wf, now)
	engine.SetSucceededIfUnset(wf, now)

	return nil
}

// renderReplacedTemplate renders wf, a Workflow created through v1alpha1, from the Tasks that replaced
// the Template it names. It reports whether there are such Tasks; without them the Template is simply
// not there.
//
// The Tasks are the Template's tasks translated to v1alpha2 (conversion.ConvertTemplate), and they
// hold what the Template said about each: its name, its place and its worker. So they are rendered as
// the tasks of a Workflow that runs them in that order, on those workers, with the hardwareMap as its
// vars, which is where the translation reads the hardwareMap from. The spec of wf cannot say so: a
// Workflow's spec does not change. Its status gets the tasks as it does from a rendered Template.
func (r *Reconciler) renderReplacedTemplate(ctx context.Context, wf *v1alpha2.Workflow, template string, now metav1.Time) (bool, error) {
	fail := func(err error) (bool, error) {
		journal.Log(ctx, "error rendering the tasks that replaced the template", "error", err)
		engine.SetRenderFailed(wf, err.Error(), now)
		return true, err
	}
	tasks := &v1alpha2.TaskList{}
	if err := r.client.List(ctx, tasks, ctrlclient.InNamespace(wf.Namespace)); err != nil {
		return fail(fmt.Errorf("listing the tasks that replaced template %s: %w", template, err))
	}
	conv, names, err := conversion.TemplateFromTasks(template, tasks.Items)
	if err != nil {
		return fail(err)
	}
	if conv == nil {
		return false, nil
	}

	// The Workflow as it would be had it been written for v1alpha2. It is not stored.
	native := wf.DeepCopy()
	var hardware *v1alpha2.SimpleReference
	if len(wf.Spec.Tasks) > 0 {
		hardware = wf.Spec.Tasks[0].Target.HardwareRef
	}
	native.Spec.Tasks = make([]v1alpha2.WorkflowTask, len(conv.Tasks))
	indices := make([]int, len(conv.Tasks))
	for i, t := range conv.Tasks {
		worker := t.Worker
		if t.WorkerKey != "" {
			var ok bool
			if worker, ok = wf.Spec.Vars[t.WorkerKey]; !ok {
				return fail(fmt.Errorf("task %q runs on the worker hardwareMap names %q, and hardwareMap has no such key", t.Name, t.WorkerKey))
			}
		}
		native.Spec.Tasks[i] = v1alpha2.WorkflowTask{
			Name:    "task-" + strconv.Itoa(i),
			TaskRef: &v1alpha2.SimpleReference{Name: names[i]},
			// Both, which a stored Workflow cannot have: the Hardware for the Task's templates,
			// and the worker the Template named, which need not be that Hardware's Agent.
			Target: v1alpha2.WorkflowTaskTarget{HardwareRef: hardware, AgentID: worker},
		}
		indices[i] = i
	}
	rendered, err := r.renderTasks(ctx, native, indices)
	if err != nil {
		return fail(err)
	}

	if conv.GlobalTimeout > 0 {
		if err := r.recordGlobalTimeout(ctx, wf, int(conv.GlobalTimeout)); err != nil {
			return fail(fmt.Errorf("error recording the global timeout: %w", err))
		}
	}
	wf.Status.Tasks = make([]v1alpha2.WorkflowTaskStatus, len(conv.Tasks))
	for i, t := range conv.Tasks {
		wf.Status.Tasks[i] = v1alpha2.WorkflowTaskStatus{
			Name:    t.Name,
			ID:      types.UID(ulid.Make().String()),
			AgentID: rendered[i].agentID,
			State:   v1alpha2.WorkflowTaskStatePending,
		}
		r.setActions(&wf.Status.Tasks[i], rendered[i].actions, now)
	}
	engine.SetRenderSucceeded(wf, now)
	engine.SetSucceededIfUnset(wf, now)
	return true, nil
}

// recordGlobalTimeout puts the global_timeout of the Template in the annotations of wf, in the cluster
// and in wf, which then has the resourceVersion that holds it.
func (r *Reconciler) recordGlobalTimeout(ctx context.Context, wf *v1alpha2.Workflow, seconds int) error {
	value := strconv.Itoa(seconds)
	if wf.Annotations[annotationGlobalTimeout] == value {
		return nil
	}
	patched := wf.DeepCopy()
	if patched.Annotations == nil {
		patched.Annotations = map[string]string{}
	}
	patched.Annotations[annotationGlobalTimeout] = value
	if err := r.client.Patch(ctx, patched, ctrlclient.MergeFrom(wf.DeepCopy())); err != nil {
		return err
	}
	// Not the whole of patched: it has the status of the cluster, which wf is about to change.
	wf.Annotations, wf.ResourceVersion = patched.Annotations, patched.ResourceVersion
	return nil
}

// renderedTask is a Workflow Task rendered.
type renderedTask struct {
	// agentID is the ID of the Agent that runs it.
	agentID string
	actions []v1alpha2.ActionStatus
}

// renderTasks renders the Workflow Tasks of wf that are spec tasks indices, in order. The Hardware of a
// task is rendered (by the backend), then the Workflow, with that Hardware as .hardware, then the Task,
// with .hardware, the rendered Workflow as .workflow and itself as .task. Each object's .references
// are its own spec.references, resolved with the backend's reference policy.
//
// An error says a task could not render for now: what it needs may not exist yet.
func (r *Reconciler) renderTasks(ctx context.Context, wf *v1alpha2.Workflow, indices []int) ([]renderedTask, error) {
	rc := r.newRenderContext(wf)
	out := make([]renderedTask, 0, len(indices))
	for _, i := range indices {
		rt, err := rc.renderTask(ctx, i)
		if err != nil {
			return nil, fmt.Errorf("error rendering task %s: %w", wf.Spec.Tasks[i].Name, err)
		}
		out = append(out, rt)
	}
	return out, nil
}

// renderContext renders the objects of one Workflow, rendering each Hardware and
// the Workflow for each Hardware once.
type renderContext struct {
	r        *Reconciler
	wf       *v1alpha2.Workflow
	hardware map[types.NamespacedName]renderedHardware
	workflow map[types.NamespacedName]map[string]any
	refs     map[string]any
	refsErr  error
	refsDone bool
}

type renderedHardware struct {
	data map[string]any
	hw   *v1alpha2.Hardware
}

func (r *Reconciler) newRenderContext(wf *v1alpha2.Workflow) *renderContext {
	return &renderContext{
		r:        r,
		wf:       wf,
		hardware: map[types.NamespacedName]renderedHardware{},
		workflow: map[types.NamespacedName]map[string]any{},
	}
}

// hardwareRef returns the Hardware spec task i runs against, in the Workflow's namespace, or nil.
func (rc *renderContext) hardwareRef(i int) *types.NamespacedName {
	if i < 0 || i >= len(rc.wf.Spec.Tasks) {
		return nil
	}
	ref := rc.wf.Spec.Tasks[i].Target.HardwareRef
	if ref == nil || ref.Name == "" {
		return nil
	}
	return &types.NamespacedName{Namespace: rc.wf.Namespace, Name: ref.Name}
}

// hardwareData returns the rendered Hardware of spec task i as template data, or nil when it has none.
func (rc *renderContext) hardwareData(ctx context.Context, i int) (map[string]any, *v1alpha2.Hardware, error) {
	key := rc.hardwareRef(i)
	if key == nil {
		return nil, nil, nil
	}
	if h, ok := rc.hardware[*key]; ok {
		return h.data, h.hw, nil
	}
	hw := &v1alpha2.Hardware{}
	if err := rc.r.client.Get(ctx, *key, hw); err != nil {
		return nil, nil, fmt.Errorf("getting hardware %s: %w", key, err)
	}
	rendered, err := rc.r.references.RenderedHardware(ctx, hw)
	if err != nil {
		return nil, nil, fmt.Errorf("getting rendered hardware %s: %w", key, err)
	}
	// Not a JSON round trip: that turns integers into float64 and replaces non-UTF-8 bytes.
	d, err := runtime.DefaultUnstructuredConverter.ToUnstructured(rendered)
	if err != nil {
		return nil, nil, fmt.Errorf("converting hardware %s to template data: %w", key, err)
	}
	rc.hardware[*key] = renderedHardware{data: d, hw: rendered}
	return d, rendered, nil
}

// workflowHardware returns the index of the spec task whose Hardware the Workflow is rendered with for
// task i: task i, or when it has no Hardware, the first task with Hardware, so that a task without
// Hardware (such as one on a Workflow's own Agent) sees the Workflow as the others do.
func (rc *renderContext) workflowHardware(i int) int {
	if rc.hardwareRef(i) != nil {
		return i
	}
	for j := range rc.wf.Spec.Tasks {
		if rc.hardwareRef(j) != nil {
			return j
		}
	}
	return i
}

// workflowDoc returns the Workflow rendered for spec task i, as template data. Its spec.vars are the
// Workflow's overlaid by the vars of task i, as a task's env overrides the Workflow's.
func (rc *renderContext) workflowDoc(ctx context.Context, i int) (map[string]any, error) {
	base, err := rc.renderedWorkflow(ctx, rc.workflowHardware(i))
	if err != nil {
		return nil, err
	}
	return overlayVars(base, i), nil
}

// renderedWorkflow returns the Workflow rendered with the Hardware of spec task h.
func (rc *renderContext) renderedWorkflow(ctx context.Context, h int) (map[string]any, error) {
	hw, _, err := rc.hardwareData(ctx, h)
	if err != nil {
		return nil, err
	}
	var key types.NamespacedName
	if k := rc.hardwareRef(h); k != nil {
		key = *k
	}
	if d, ok := rc.workflow[key]; ok {
		return d, nil
	}
	doc, err := runtime.DefaultUnstructuredConverter.ToUnstructured(rc.wf)
	if err != nil {
		return nil, fmt.Errorf("converting workflow to template data: %w", err)
	}
	delete(doc, "status")
	if render.HasTemplates(doc, render.WithSkip(skipWorkflowPath)) {
		if !rc.refsDone {
			rc.refs, rc.refsErr = rc.r.references.ResolveReferencesFor(ctx, types.NamespacedName{Namespace: rc.wf.Namespace, Name: rc.wf.Name}, rc.wf.Spec.References)
			rc.refsDone = true
		}
		data := map[string]any{templateDataReferences: rc.refs}
		if hw != nil {
			data[templateDataHardware] = hw
		}
		if _, err := render.Value(doc, data,
			render.WithSelfKey(templateDataWorkflow),
			render.WithFuncs(funcmap.New()),
			render.WithSkip(skipWorkflowPath),
		); err != nil {
			return nil, fmt.Errorf("rendering workflow: %w", errors.Join(rc.refsErr, err))
		}
	}
	rc.workflow[key] = doc
	return doc, nil
}

// overlayVars returns a copy of the rendered Workflow doc whose spec.vars are overlaid by the vars of
// spec task i.
func overlayVars(doc map[string]any, i int) map[string]any {
	out := runtime.DeepCopyJSON(doc)
	spec, _ := out["spec"].(map[string]any)
	tasks, _ := spec["tasks"].([]any)
	if i < 0 || i >= len(tasks) {
		return out
	}
	task, _ := tasks[i].(map[string]any)
	taskVars, _ := task["vars"].(map[string]any)
	if len(taskVars) == 0 {
		return out
	}
	vars, _ := spec["vars"].(map[string]any)
	if vars == nil {
		vars = map[string]any{}
	}
	maps.Copy(vars, taskVars)
	spec["vars"] = vars
	return out
}

// renderTask renders spec task i of the Workflow.
func (rc *renderContext) renderTask(ctx context.Context, i int) (renderedTask, error) {
	var none renderedTask
	t := rc.wf.Spec.Tasks[i]
	if t.TaskRef == nil {
		return none, errors.New("it has no taskRef")
	}
	hwData, hw, err := rc.hardwareData(ctx, i)
	if err != nil {
		return none, err
	}
	wfDoc, err := rc.workflowDoc(ctx, i)
	if err != nil {
		return none, err
	}
	wf := &v1alpha2.Workflow{}
	if err := runtime.DefaultUnstructuredConverter.FromUnstructured(wfDoc, wf); err != nil {
		return none, fmt.Errorf("converting rendered workflow: %w", err)
	}
	spec := wf.Spec.Tasks[i]

	taskKey := types.NamespacedName{Namespace: rc.wf.Namespace, Name: t.TaskRef.Name}
	task := &v1alpha2.Task{}
	if err := rc.r.client.Get(ctx, taskKey, task); err != nil {
		return none, fmt.Errorf("getting task %s: %w", taskKey, err)
	}
	taskDoc, err := runtime.DefaultUnstructuredConverter.ToUnstructured(task)
	if err != nil {
		return none, fmt.Errorf("converting task %s to template data: %w", taskKey, err)
	}
	if render.HasTemplates(taskDoc, render.WithSkip(skipTaskPath)) {
		refs, refErr := rc.r.references.ResolveReferencesFor(ctx, taskKey, task.Spec.References)
		data := map[string]any{}
		data[templateDataReferences] = refs
		data[templateDataWorkflow] = wfDoc
		if hwData != nil {
			data[templateDataHardware] = hwData
		}
		if _, err := render.Value(taskDoc, data,
			render.WithSelfKey(templateDataTask),
			render.WithFuncs(funcmap.New()),
			render.WithSkip(skipTaskPath),
		); err != nil {
			return none, fmt.Errorf("rendering task %s: %w", taskKey, errors.Join(refErr, err))
		}
		rendered := &v1alpha2.Task{}
		if err := runtime.DefaultUnstructuredConverter.FromUnstructured(taskDoc, rendered); err != nil {
			return none, fmt.Errorf("converting rendered task %s: %w", taskKey, err)
		}
		task = rendered
	}

	agent := spec.Target.AgentID
	if agent == "" && hw != nil && hw.Spec.Agent != nil {
		agent = hw.Spec.Agent.ID
	}
	if agent == "" {
		return none, errors.New("it has no agentID, and no Hardware with one")
	}
	rt := renderedTask{agentID: agent}
	for _, a := range task.Spec.Actions {
		if !runs(a.If) {
			continue
		}
		a.Env = mergeEnv(task.Spec.Env, wf.Spec.Env, spec.Env, a.Env)
		a.Volumes = mergeVolumes(task.Spec.Volumes, wf.Spec.Volumes, spec.Volumes, a.Volumes)
		rt.actions = append(rt.actions, v1alpha2.ActionStatus{
			Action: a,
			ID:     types.UID(ulid.Make().String()),
			State:  v1alpha2.ActionStatePending,
		})
	}
	return rt, nil
}

// renderedWorkflowFor returns wf with its templates rendered for status task j, for the boot options of
// that task. A Workflow in v1alpha1 compatibility mode is not templated.
func (r *Reconciler) renderedWorkflowFor(ctx context.Context, wf *v1alpha2.Workflow, j int) (*v1alpha2.Workflow, error) {
	i := engine.SpecIndex(wf, j)
	if engine.Compat(wf) || i < 0 {
		return wf, nil
	}
	rc := r.newRenderContext(wf)
	doc, err := rc.workflowDoc(ctx, i)
	if err != nil {
		return nil, err
	}
	out := &v1alpha2.Workflow{}
	if err := runtime.DefaultUnstructuredConverter.FromUnstructured(doc, out); err != nil {
		return nil, fmt.Errorf("converting rendered workflow: %w", err)
	}
	out.Status = wf.Status
	return out, nil
}

// runs reports whether an Action runs, given its rendered if field: empty or
// "true" in any case runs it, anything else skips it.
func runs(cond string) bool {
	return cond == "" || strings.EqualFold(cond, "true")
}

// mergeEnv returns the environments merged, each over those before it.
func mergeEnv(envs ...map[string]string) map[string]string {
	var out map[string]string
	for _, e := range envs {
		if len(e) == 0 {
			continue
		}
		if out == nil {
			out = map[string]string{}
		}
		maps.Copy(out, e)
	}
	return out
}

// mergeVolumes returns the volumes one after the other.
func mergeVolumes(vols ...[]v1alpha2.Volume) []v1alpha2.Volume {
	return slices.Concat(vols...)
}

// Paths a Workflow does not render: everything but its spec, its references, and the Agents and the
// references to the Hardware and Task each task uses, which are read before rendering.
var workflowRefPath = regexp.MustCompile(`^spec\.agents($|[.\[])|^spec\.tasks\[\d+\]\.(taskRef|target)($|[.\[])`)

func skipWorkflowPath(path string) bool {
	return skipOutsideSpec(path) || workflowRefPath.MatchString(path)
}

// skipTaskPath reports the paths a Task does not render: everything but its spec, and its references.
func skipTaskPath(path string) bool {
	return skipOutsideSpec(path)
}

func skipOutsideSpec(path string) bool {
	rest, ok := strings.CutPrefix(path, "spec")
	if !ok || (rest != "" && rest[0] != '.' && rest[0] != '[') {
		return true
	}
	return rest == ".references" || strings.HasPrefix(rest, ".references.") || strings.HasPrefix(rest, ".references[")
}
