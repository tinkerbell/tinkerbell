package grpc

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/go-logr/logr"
	v1alpha1 "github.com/tinkerbell/tinkerbell/api/v1alpha1/tinkerbell"
	v1alpha2 "github.com/tinkerbell/tinkerbell/api/v1alpha2/tinkerbell"
	"github.com/tinkerbell/tinkerbell/pkg/constant"
	"github.com/tinkerbell/tinkerbell/pkg/data"
	"github.com/tinkerbell/tinkerbell/pkg/journal"
	"github.com/tinkerbell/tinkerbell/pkg/proto"
	"github.com/tinkerbell/tinkerbell/tink/internal/engine"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
)

const (
	errInvalidWorkflowID = "invalid workflow id"
	errInvalidTaskName   = "invalid task name"
	errInvalidActionName = "invalid action name"

	// maxAnnotationSize is the maximum allowed size for agent attributes annotations.
	maxAnnotationSize = 64 * 1024 // 64KB
)

var (
	ErrBackendRead  = errors.New("error reading from backend")
	ErrBackendWrite = errors.New("error writing to backend")
)

type Backend interface {
	WorkflowReader
	WorkflowUpdater
	WorkflowLister
	HardwareReader
	HardwareFilterer
	HardwareUpdater
	HardwareInBandAttributesApplier
}

type WorkflowCreator interface {
	CreateWorkflow(ctx context.Context, wf *v1alpha2.Workflow) error
}

type WorkflowReader interface {
	ReadWorkflow(ctx context.Context, name, namespace string) (*v1alpha2.Workflow, error)
}

type WorkflowLister interface {
	ListWorkflows(ctx context.Context, opts data.WorkflowFilter) ([]v1alpha2.Workflow, error)
}

type WorkflowUpdater interface {
	UpdateWorkflow(ctx context.Context, wf *v1alpha2.Workflow, opts data.UpdateOptions) error
}

// WorkflowRuleSetLister lists the deprecated v1alpha1 WorkflowRuleSets, which only exist in v1alpha1.
type WorkflowRuleSetLister interface {
	ListWorkflowRuleSets(ctx context.Context, opts data.WorkflowFilter) ([]v1alpha1.WorkflowRuleSet, error)
}

type HardwareReader interface {
	ReadHardware(ctx context.Context, name, namespace string) (*v1alpha2.Hardware, error)
}

type HardwareFilterer interface {
	FilterHardware(ctx context.Context, opts data.HardwareFilter) (*v1alpha2.Hardware, error)
}

type HardwareUpdater interface {
	UpdateHardware(ctx context.Context, hw *v1alpha2.Hardware, opts data.UpdateOptions) error
}

type HardwareInBandAttributesApplier interface {
	ApplyHardwareInBandAttributes(ctx context.Context, name, namespace string, attrs *v1alpha2.Attributes) error
}

type HardwareCreator interface {
	CreateHardware(ctx context.Context, hw *v1alpha2.Hardware) error
}

// Handler is a server that implements a workflow API.
//
// Each request is a single attempt; the returned gRPC status code tells the client whether
// and when to retry. See docs/technical/designs/AGENT_SERVER_RETRY.md.
type Handler struct {
	Logger           logr.Logger
	Backend          Backend
	NowFunc          func() time.Time
	AutoCapabilities AutoCapabilities

	proto.UnimplementedWorkflowServiceServer
}

type Option func(*Handler)

func NewHandler(opts ...Option) *Handler {
	h := &Handler{
		NowFunc: time.Now,
	}

	for _, opt := range opts {
		opt(h)
	}

	return h
}

// now returns the time of the request.
func (h *Handler) now() metav1.Time {
	if h.NowFunc != nil {
		return metav1.NewTime(h.NowFunc())
	}
	return metav1.Now()
}

func (h *Handler) GetAction(ctx context.Context, req *proto.ActionRequest) (*proto.ActionResponse, error) {
	select {
	case <-ctx.Done():
		return nil, status.Error(codes.Unavailable, "server shutting down")
	default:
	}

	ctx = journal.New(ctx)
	log := h.Logger.WithValues("agent", req.GetAgentId())
	defer func() {
		log.V(1).Info("GetAction code flow journal", "journal", journal.Journal(ctx))
	}()
	if req.GetAgentId() == "" {
		journal.Log(ctx, "invalid Agent ID")
		return nil, status.Errorf(codes.InvalidArgument, "invalid Agent ID")
	}

	attrs := convert(req.GetAgentAttributes())

	// hwRef is used in auto discovery and enrollment to avoid multiple lookups of the Hardware object.
	var hwRef *v1alpha2.Hardware
	var hwErr error
	// handle auto discovery
	if h.AutoCapabilities.Discovery.Enabled {
		journal.Log(ctx, "auto discovery triggered")
		// Check if there is an existing Hardware Object.
		// If not, Discovery creates one.
		hw, err := h.Discover(ctx, req.GetAgentId(), attrs)
		if err != nil {
			journal.Log(ctx, "error auto discovering Hardware", "error", err)
			log.Error(err, "error auto discovering Hardware")
			hw = hwRef
			hwErr = err
			// We don't return the error here as we don't want to disrupt any Workflows from running.
		}
		hwRef = hw
	}

	wfs, err := h.Backend.ListWorkflows(ctx, data.WorkflowFilter{ByAgentID: req.GetAgentId()})
	if err != nil {
		// TODO: This is where we handle auto capabilities
		journal.Log(ctx, "error getting Workflows", "error", err)
		return nil, errors.Join(ErrBackendRead, status.Errorf(codes.Internal, "error getting workflows: %v", err))
	}
	if len(wfs) == 0 {
		if h.AutoCapabilities.Enrollment.Enabled {
			journal.Log(ctx, "auto enrollment triggered")
			// If auto discovery is disabled, we do a Hardware object lookup.
			// If auto discovery is enabled, we rely on the lookup and/or creation of a Hardware object from the Discover method.
			// This means that only one Hardware lookup call is every made to the backend.
			if !h.AutoCapabilities.Discovery.Enabled {
				hwRef, hwErr = h.hardware(ctx, req.GetAgentId())
			}
			// Enrolling as if there were no Hardware would bypass its enrollmentEnabled and namespace.
			if err := hardwareLookupError(ctx, log, req.GetAgentId(), hwErr); err != nil {
				return nil, err
			}
			return nil, h.enroll(ctx, req.GetAgentId(), attrs, hwRef)
		}
		journal.Log(ctx, "no Workflow found")
		return nil, status.Error(codes.NotFound, "no Workflows found")
	}

	journal.Log(ctx, "found Workflows", "workflows", len(wfs))
	// Scan every Workflow for this agent instead of returning on the first
	// ineligible one. Terminal Workflows keep their current Agent and so remain
	// in the agent-ID index indefinitely; returning early would let one of them
	// permanently shadow a later pending/running Workflow assigned to the same
	// agent, so its Action would never be served.
	var wf *v1alpha2.Workflow
	var ti int
	var preparing, notRunning, notAssigned bool
	for i := range wfs {
		w := &wfs[i]
		if len(w.Status.Tasks) == 0 {
			continue
		}
		j, _, ok := engine.Current(w)
		if !ok || engine.Finished(w) {
			journal.Log(ctx, "Workflow is finished")
			notRunning = true
			continue
		}
		task := &w.Status.Tasks[j]
		// Don't serve Actions while a task's boot operations run, or before the Workflow starts it.
		// This is to prevent the Agent from starting Actions before Workflow boot options are performed.
		switch task.State {
		case v1alpha2.WorkflowTaskStatePreparing:
			journal.Log(ctx, "Workflow is in preparing state")
			preparing = true
			continue
		case v1alpha2.WorkflowTaskStateWaitingForAgent, v1alpha2.WorkflowTaskStateRunning:
		case v1alpha2.WorkflowTaskStatePending, v1alpha2.WorkflowTaskStateFinishing, v1alpha2.WorkflowTaskStateSucceeded, v1alpha2.WorkflowTaskStateFailed:
			journal.Log(ctx, "Workflow not in pending or running state")
			notRunning = true
			continue
		}
		// This check goes after the state check, so that multi task Workflows are served by the Agent of the current task.
		if task.AgentID != req.GetAgentId() {
			journal.Log(ctx, "Task not assigned to Agent")
			notAssigned = true
			continue
		}
		wf, ti = w, j
		break
	}
	if wf == nil {
		switch {
		case preparing:
			return nil, status.Error(codes.FailedPrecondition, "Workflow is in preparing state")
		case notRunning:
			return nil, status.Error(codes.FailedPrecondition, "Workflow not in pending or running state")
		case notAssigned:
			return nil, status.Error(codes.NotFound, "Task not assigned to Agent")
		default:
			journal.Log(ctx, "no Tasks found in Workflow")
			return nil, status.Error(codes.NotFound, "no Tasks found in Workflow")
		}
	}
	journal.Log(ctx, "found Workflow", "workflow", wf.Name)

	task := &wf.Status.Tasks[ti]
	_, ai, _ := engine.Current(wf)
	// The first Action of the Workflow's first task annotates the Hardware with the Agent's attributes. This
	// is called at most once for the whole Workflow, to avoid unnecessary backend reads.
	if ai == 0 && ti == firstTaskWithActions(wf.Status.Tasks) {
		journal.Log(ctx, "first Task, first Action")
		hwRef = h.resolveAndAnnotateHardware(ctx, log, hwRef, hardwareKey(wf, ti), attrs)
	}
	// Applied independently of the legacy annotation above, and on whichever Task's first Action is
	// currently being served (not just the Workflow's overall first Task): the Agent handling the
	// Workflow's first Task is often an administrative Agent (e.g. for Netbox/network setup), not the
	// Agent running on the target Hardware itself. Deferred until after the Task-assignment check above
	// so an unassigned/spoofed Agent can't get its attributes written to Hardware status.
	if ai == 0 {
		h.resolveAndApplyInBandAttributes(ctx, log, hwRef, hardwareKey(wf, ti), req.GetAgentId(), attrs)
	}

	// The Agent checked in: a task rendered when it does (OnCheckIn) is rendered from the state it moves to.
	// The Action it is given runs from now on.
	before := wf.Status.DeepCopy()
	now := h.now()
	engine.CheckIn(wf, now)
	engine.Start(wf, now)
	// An Action that is served is always written, even when it is served again: the write fails with a
	// conflict when the Workflow was read from a stale cache, in which the Action may have finished already,
	// and the Agent retries.
	if serving := ai >= 0 && len(task.Actions) > 0; serving || !equality.Semantic.DeepEqual(before, &wf.Status) {
		if err := h.Backend.UpdateWorkflow(ctx, wf, data.UpdateOptions{StatusOnly: true}); err != nil {
			if apierrors.IsConflict(err) {
				return nil, status.Errorf(codes.Aborted, "error writing current state: %v", err)
			}
			return nil, errors.Join(ErrBackendWrite, status.Errorf(codes.Internal, "error writing current state: %v", err))
		}
	}

	if len(task.Actions) == 0 || ai < 0 {
		journal.Log(ctx, "no Actions found")
		return nil, status.Error(codes.NotFound, "no Actions found")
	}
	action := &task.Actions[ai]

	ar := &proto.ActionResponse{
		WorkflowId: toPtr(wf.Namespace + "/" + wf.Name),
		TaskId:     toPtr(string(task.ID)),
		AgentId:    toPtr(req.GetAgentId()),
		ActionId:   toPtr(string(action.ID)),
		Name:       toPtr(action.Name),
		Image:      toPtr(action.Image),
		// An Action without a timeout has none: the Agent applies none for 0.
		Timeout:     toPtr(pointerValue(action.TimeoutSeconds)),
		Command:     actionCommand(action.Action),
		Volumes:     volumes(action.Volumes),
		Environment: environment(action.Env),
		// The v1alpha1 top-level pid is namespaces.pid in v1alpha2.
		Pid: toPtr(action.Namespaces.PID),
	}
	if action.Namespaces != (v1alpha2.Namespaces{}) {
		// Pass the namespace values through to the agent as-is. The container
		// runtime interprets them (e.g. network "host" shares the host's
		// network namespace); the server does not impose any semantics.
		ar.Namespaces = &proto.Namespaces{
			Network: toPtr(action.Namespaces.Network),
			Pid:     toPtr(action.Namespaces.PID),
		}
	}

	log.Info("sending action", "action", ar, "actionID", action.ID)
	journal.Log(ctx, "sending Action", "action", ar)
	return ar, nil
}

// actionCommand returns the command the Agent runs for an action, as a v1alpha1 action command: the
// executable followed by its arguments.
func actionCommand(a v1alpha2.Action) []string {
	if a.Command != "" {
		return append([]string{a.Command}, a.Args...)
	}
	if len(a.Args) > 0 {
		return append([]string(nil), a.Args...)
	}
	return nil
}

func volumes(vs []v1alpha2.Volume) []string {
	var out []string
	for _, v := range vs {
		out = append(out, string(v))
	}
	return out
}

// environment returns env as the Agent runs it: KEY=value, sorted. The Workflow Task's env, the
// Workflow's and the Task's are merged into the rendered Action already.
func environment(env map[string]string) []string {
	resp := []string{}
	for k, v := range env {
		resp = append(resp, fmt.Sprintf("%s=%s", k, v))
	}
	sort.Strings(resp)
	return resp
}

func pointerValue[T any](p *T) T {
	if p == nil {
		var zero T
		return zero
	}
	return *p
}

// firstTaskWithActions returns the index of the first rendered task with actions, or 0.
func firstTaskWithActions(tasks []v1alpha2.WorkflowTaskStatus) int {
	for i := range tasks {
		if len(tasks[i].Actions) > 0 {
			return i
		}
	}
	return 0
}

// hardwareKey returns the Hardware status task j runs against, or nil. It is in the Workflow's namespace.
func hardwareKey(wf *v1alpha2.Workflow, j int) *types.NamespacedName {
	ref := engine.HardwareRef(wf, j)
	if ref == nil {
		return nil
	}
	return &types.NamespacedName{Namespace: wf.Namespace, Name: ref.Name}
}

// workflowStateName is the v1alpha1 name of the state of wf, for the Agent: that of its current task, or
// of the Workflow when it finished.
func workflowStateName(wf *v1alpha2.Workflow) v1alpha1.WorkflowState {
	switch {
	case engine.Succeeded(wf):
		return v1alpha1.WorkflowStateSuccess
	case engine.Finished(wf):
		return v1alpha1.WorkflowStateFailed
	}
	if j, _, ok := engine.Current(wf); ok {
		return v1alpha1.StateToV1Alpha1(wf.Status.Tasks[j].State)
	}
	return v1alpha1.WorkflowStateSuccess
}

func (h *Handler) ReportActionStatus(ctx context.Context, req *proto.ActionStatusRequest) (*proto.ActionStatusResponse, error) {
	// 1. Validate the request
	namespace, name, ok := strings.Cut(req.GetWorkflowId(), "/")
	if !ok || namespace == "" || name == "" {
		return nil, status.Errorf(codes.InvalidArgument, errInvalidWorkflowID)
	}
	if req.GetTaskId() == "" {
		return nil, status.Errorf(codes.InvalidArgument, errInvalidTaskName)
	}
	if req.GetActionId() == "" {
		return nil, status.Errorf(codes.InvalidArgument, errInvalidActionName)
	}
	// 2. Get the workflow
	wf, err := h.Backend.ReadWorkflow(ctx, name, namespace)
	if err != nil {
		if apierrors.IsNotFound(err) {
			return nil, status.Errorf(codes.NotFound, "workflow %s not found", req.GetWorkflowId())
		}
		return nil, errors.Join(ErrBackendRead, status.Errorf(codes.Internal, "error getting workflow: %v", err))
	}
	// 3. Find the Action in the workflow from the request: by the ULIDs of its task and itself, the ones
	// the Agent was given.
	for ti := range wf.Status.Tasks {
		task := &wf.Status.Tasks[ti]
		if string(task.ID) != req.GetTaskId() || task.AgentID != req.GetAgentId() {
			continue
		}
		for ai := range task.Actions {
			action := &task.Actions[ai]
			if string(action.ID) != req.GetActionId() {
				continue
			}
			finished := false
			switch req.GetActionState() {
			case proto.ActionStatusRequest_SUCCESS, proto.ActionStatusRequest_FAILED, proto.ActionStatusRequest_TIMEOUT:
				finished = true
			case proto.ActionStatusRequest_UNSPECIFIED, proto.ActionStatusRequest_PENDING, proto.ActionStatusRequest_RUNNING:
			}
			// No Action runs while the Workflow finished, or its task has not started, boots, or finishes: a
			// report can only be stale.
			if engine.Finished(wf) || (task.State != v1alpha2.WorkflowTaskStateWaitingForAgent && task.State != v1alpha2.WorkflowTaskStateRunning) {
				if finished {
					return &proto.ActionStatusResponse{}, nil
				}
				return nil, status.Errorf(codes.FailedPrecondition, "Workflow is in %s state", workflowStateName(wf))
			}
			state, reason := reportedState(req.GetActionState())
			if state == "" {
				return nil, status.Errorf(codes.InvalidArgument, "invalid action state %s", req.GetActionState())
			}
			// A retried report of a finished action, or a report for an action that is not the one the
			// Workflow is at, is stale: recording it again would hand the Workflow over a second time.
			if cur, curAction, _ := engine.Current(wf); cur != ti || curAction != ai || (finished && action.State == state) {
				if finished {
					return &proto.ActionStatusResponse{}, nil
				}
				return nil, status.Errorf(codes.FailedPrecondition, "task %s is finished", task.Name)
			}

			// 4. Record the report, and move the Workflow on.
			now := h.now()
			engine.CheckIn(wf, now)
			message := req.GetMessage().GetMessage()
			switch state {
			case v1alpha2.ActionStateSucceeded:
				engine.Advance(wf, now)
			case v1alpha2.ActionStateFailed:
				msg := fmt.Sprintf("action %q of task %q: %s", action.Name, task.Name, strings.ToLower(req.GetActionState().String()))
				if message != "" {
					msg += ": " + message
				}
				engine.FailTask(wf, ti, ai, reason, msg, now)
			case v1alpha2.ActionStateRunning:
				engine.Start(wf, now)
			case v1alpha2.ActionStatePending:
				// Nothing started: only the Agent's message is recorded.
			}
			// The times are the Agent's.
			action.StartTime = &metav1.Time{Time: req.GetExecutionStart().AsTime()}
			if finished {
				action.EndTime = &metav1.Time{Time: req.GetExecutionStop().AsTime()}
			}
			action.Message = message
			if err := h.Backend.UpdateWorkflow(ctx, wf, data.UpdateOptions{StatusOnly: true}); err != nil {
				code := codes.Internal
				if apierrors.IsConflict(err) {
					code = codes.Aborted
				}
				return nil, status.Errorf(code, "error writing report status: %v", err)
			}
			return &proto.ActionStatusResponse{}, nil
		}
	}

	return nil, status.Error(codes.NotFound, "action not found")
}

// reportedState returns the state of an Action that an Agent's report of state means, and for a failure the
// reason. It is empty for a state that is no state of an Action.
func reportedState(s proto.ActionStatusRequest_StateType) (v1alpha2.ActionState, string) {
	switch s {
	case proto.ActionStatusRequest_SUCCESS:
		return v1alpha2.ActionStateSucceeded, ""
	case proto.ActionStatusRequest_RUNNING:
		return v1alpha2.ActionStateRunning, ""
	case proto.ActionStatusRequest_PENDING:
		return v1alpha2.ActionStatePending, ""
	case proto.ActionStatusRequest_FAILED:
		return v1alpha2.ActionStateFailed, v1alpha2.ReasonActionFailed
	case proto.ActionStatusRequest_TIMEOUT:
		return v1alpha2.ActionStateFailed, v1alpha2.ReasonTimedOut
	case proto.ActionStatusRequest_UNSPECIFIED:
	}
	return "", ""
}

// resolveAndAnnotateHardware resolves the Hardware object for a Workflow and persists agent attributes
// as a legacy annotation. This is only called on the very first action of the Workflow's first Task to
// avoid unnecessary backend reads; see updateHardwareWithAttributes for why the annotation, once set, is
// never refreshed by later Workflow runs. The resolved Hardware is returned so callers that need it again
// in the same request (e.g. for status.attributes.inBand) don't have to re-read it from the backend.
func (h *Handler) resolveAndAnnotateHardware(ctx context.Context, log logr.Logger, hwRef *v1alpha2.Hardware, ref *types.NamespacedName, attrs *data.AgentAttributes) *v1alpha2.Hardware {
	if attrs == nil {
		return hwRef
	}
	hwRef = h.resolveHardware(ctx, hwRef, ref)
	if hwRef == nil {
		return nil
	}
	if err := h.updateHardwareWithAttributes(ctx, log, hwRef, attrs); err != nil {
		journal.Log(ctx, "error updating Hardware with attributes", "error", err)
		log.Error(err, "error updating Hardware with attributes")
	}
	return hwRef
}

// updateHardwareWithAttributes updates the Hardware with the given attributes annotation if it doesn't already have it.
// It uses a merge-patch (rather than a full update) to avoid conflicts with other controllers that may be
// modifying the same Hardware object concurrently (e.g. the workflow controller toggling netboot).
func (h *Handler) updateHardwareWithAttributes(ctx context.Context, log logr.Logger, hw *v1alpha2.Hardware, attrs *data.AgentAttributes) error {
	if hw == nil || attrs == nil || hw.Annotations[constant.AttributesAnnotation] != "" {
		return nil
	}

	// Take a snapshot before mutation so the backend can compute a minimal merge-patch.
	original := hw.DeepCopy()

	if hw.Annotations == nil {
		hw.Annotations = make(map[string]string)
	}

	a, err := json.Marshal(attrs)
	if err != nil {
		return fmt.Errorf("error marshaling attributes for annotation: %w", err)
	}
	if len(a) > maxAnnotationSize {
		return fmt.Errorf("agent attributes annotation exceeds %dKB limit (%d bytes)", maxAnnotationSize/1024, len(a))
	}

	hw.Annotations[constant.AttributesAnnotation] = string(a)
	if err := h.Backend.UpdateHardware(ctx, hw, data.UpdateOptions{PatchFrom: original}); err != nil {
		return fmt.Errorf("error updating Hardware with attributes annotation: %w", err)
	}

	journal.Log(ctx, "updated Hardware with attributes annotation", "hardware", hw.Name)
	log.Info("updated Hardware with attributes annotation", "hardware", hw.Name)

	return nil
}

// resolveAndApplyInBandAttributes resolves the Hardware object for a Workflow and applies the calling
// Agent's attributes to status.attributes.inBand, but only when the calling Agent is the Hardware's own
// Agent (hw.Spec.Agent.ID) - other Agents used by the Workflow (e.g. an administrative Agent handling
// network or Netbox tasks) don't run on the target Hardware and would otherwise overwrite its in-band
// attributes with unrelated data. Unlike the legacy annotation, this is applied every time a matching
// Agent reports in, regardless of any existing value, so Hardware changes or a Tink Agent update are
// reflected on the next report rather than being permanently masked by the first one ever recorded.
func (h *Handler) resolveAndApplyInBandAttributes(ctx context.Context, log logr.Logger, hwRef *v1alpha2.Hardware, ref *types.NamespacedName, agentID string, attrs *data.AgentAttributes) {
	if attrs == nil {
		return
	}
	hwRef = h.resolveHardware(ctx, hwRef, ref)
	if hwRef == nil || hwRef.Spec.Agent == nil || hwRef.Spec.Agent.ID != agentID {
		return
	}
	// inBandAttributesFromAgent(attrs) only returns nil when attrs is nil, already
	// ruled out by the guard above, so inBand is always non-nil here.
	inBand := inBandAttributesFromAgent(attrs)
	// Convert first, normalize second. This removes empty '{}' components from showing up in the Kubernetes API, which would otherwise be serialized as present but empty rather than absent.
	inBand.PruneEmpty()
	inBand.CollectionMethod = "agent"
	inBand.LastUpdated = &metav1.Time{Time: h.NowFunc()}
	if err := h.Backend.ApplyHardwareInBandAttributes(ctx, hwRef.Name, hwRef.Namespace, inBand); err != nil {
		journal.Log(ctx, "error applying Hardware status.attributes.inBand", "error", err)
		log.Error(err, "error applying Hardware status.attributes.inBand")
	}
}

// resolveHardware returns hwRef unchanged if already resolved, otherwise reads the Hardware ref names from
// the backend. It returns nil when neither is set.
func (h *Handler) resolveHardware(ctx context.Context, hwRef *v1alpha2.Hardware, ref *types.NamespacedName) *v1alpha2.Hardware {
	if hwRef != nil {
		return hwRef
	}
	if ref == nil {
		return nil
	}
	hw, err := h.Backend.ReadHardware(ctx, ref.Name, ref.Namespace)
	if err != nil {
		return nil
	}
	return hw
}

func toPtr[T any](v T) *T {
	return &v
}
