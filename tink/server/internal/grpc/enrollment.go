package grpc

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"

	"github.com/go-logr/logr"
	"github.com/tinkerbell/tinkerbell/api/conversion"
	"github.com/tinkerbell/tinkerbell/api/v1alpha1/tinkerbell"
	v1alpha2 "github.com/tinkerbell/tinkerbell/api/v1alpha2/tinkerbell"
	"github.com/tinkerbell/tinkerbell/pkg/constant"
	"github.com/tinkerbell/tinkerbell/pkg/data"
	"github.com/tinkerbell/tinkerbell/pkg/journal"
	"github.com/tinkerbell/tinkerbell/tink/internal/engine"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"quamina.net/go/quamina"
)

const (
	workflowPrefix = "enrollment-"
)

// match is the best match of one kind so far: a WorkflowRuleSet, or a workflowAutoCreation rule of a Policy.
type match struct {
	wrs    tinkerbell.WorkflowRuleSet
	policy *v1alpha2.Policy
	rule   v1alpha2.WorkflowRule
	// numMatches is how many patterns of a WorkflowRuleSet matched. A Policy rule has one pattern.
	numMatches int
}

// priority is the priority of the match: that of a Policy rule, 0 for a WorkflowRuleSet.
func (m *match) priority() int32 {
	if m.policy == nil {
		return 0
	}
	return m.rule.Priority
}

// enroll creates a Workflow for an agentID by matching the attr against the workflowAutoCreation rules of
// Policies and against WorkflowRuleSets. For the Agent of a Hardware, a WorkflowRuleSet translated to a
// Policy is matched only through that Policy, so it never creates a Workflow twice.
//
// The rule with the highest priority wins. WorkflowRuleSets have priority 0, and of those the
// one matching the most patterns wins, as in v1alpha1. A Policy rule matches the Agent's attributes in
// the Attributes shape (inBandAttributesFromAgent), a WorkflowRuleSet in the legacy pkg/data shape.
// Of equal priority, the first namespace, then name wins; of the rules of one Policy, the first rule name.
//
// Even on success it returns a NotFound status, because the new Workflow has no Action
// until the Tink Controller reconciles it.
// auto enrollment through WorkflowRuleSets does not support Templates with multiple Agents defined.
func (h *Handler) enroll(ctx context.Context, agentID string, attr *data.AgentAttributes, hardware *v1alpha2.Hardware) error {
	log := h.Logger.WithValues("agentID", agentID)
	// If auto enrollment is not enabled, then we do not create a Workflow for the AgentID.
	if hardware != nil && (hardware.Spec.Workflows == nil || !pointerValue(hardware.Spec.Workflows.EnrollmentEnabled)) {
		journal.Log(ctx, "auto enrollment is disabled for this hardware", "hardware", hardware.Name)
		return status.Errorf(codes.FailedPrecondition, "auto enrollment is disabled for this hardware")
	}

	var policies []v1alpha2.Policy
	if h.AutoCapabilities.Enrollment.PolicyLister != nil {
		var err error
		if policies, err = h.AutoCapabilities.Enrollment.ListPolicies(ctx, data.WorkflowFilter{}); err != nil {
			journal.Log(ctx, "error getting policies", "error", err)
			return errors.Join(ErrBackendRead, status.Errorf(codes.Internal, "error getting policies: %v", err))
		}
	}
	// Get all WorkflowRuleSets and check if there is a match to the AgentID or the Attributes (if Attributes are provided by request)
	// using github.com/timbray/quamina
	// If there is a match, create a Workflow for the AgentID.
	wrs, err := h.AutoCapabilities.Enrollment.ListWorkflowRuleSets(ctx, data.WorkflowFilter{})
	if err != nil {
		journal.Log(ctx, "error getting workflow rules", "error", err)
		return errors.Join(ErrBackendRead, status.Errorf(codes.Internal, "error getting workflow rules: %v", err))
	}
	// The backend lists WorkflowRuleSets and Policies in no particular order. Sort them by namespace,
	// then name, so that of equal priority the first of them always wins.
	slices.SortFunc(wrs, func(a, b tinkerbell.WorkflowRuleSet) int {
		return cmp.Or(cmp.Compare(a.Namespace, b.Namespace), cmp.Compare(a.Name, b.Name))
	})
	slices.SortFunc(policies, func(a, b v1alpha2.Policy) int {
		return cmp.Or(cmp.Compare(a.Namespace, b.Namespace), cmp.Compare(a.Name, b.Name))
	})
	name, err := makeValidName(agentID, workflowPrefix)
	if err != nil {
		journal.Log(ctx, "error making agentID a valid Kubernetes name", "error", err)
		return status.Errorf(codes.Internal, "error making agentID a valid Kubernetes name: %v", err)
	}
	log = log.WithValues("workflowName", name)

	event, err := matchEvent(attr)
	if err != nil {
		journal.Log(ctx, "error marshalling attributes to json", "error", err)
		return status.Errorf(codes.Internal, "error marshalling attributes to json: %v", err)
	}
	policyEvent, err := policyMatchEvent(attr)
	if err != nil {
		journal.Log(ctx, "error marshalling attributes to json", "error", err)
		return status.Errorf(codes.Internal, "error marshalling attributes to json: %v", err)
	}

	// Rule sets the Tink controller translated to a Policy, which enrolls in their place: the
	// controller deletes such a rule set, and until it has, the rule set must not enroll beside its
	// Policy. A Policy enrolls only the Agent of a Hardware, so an Agent without one is enrolled by
	// the rule sets that are left.
	translated := map[types.NamespacedName]bool{}
	if hardware != nil {
		for _, p := range policies {
			if name := conversion.PolicyRuleSet(&p); name != "" {
				translated[types.NamespacedName{Namespace: p.Namespace, Name: name}] = true
			}
		}
	}

	bestRuleSet := h.bestRuleSet(ctx, log, wrs, translated, event, hardware)
	bestPolicy := h.bestPolicyRule(ctx, log, policies, policyEvent, hardware)

	final := bestRuleSet
	if bestPolicy != nil && (bestRuleSet == nil || policyBeforeRuleSet(bestPolicy, bestRuleSet)) {
		final = bestPolicy
	}
	if final == nil {
		journal.Log(ctx, "no WorkflowRuleSet or Policy matched")
		return status.Errorf(codes.NotFound, "no Workflow Rule Sets or Policies found or matched for Agent %s", agentID)
	}

	var wf *v1alpha2.Workflow
	var from string
	if final.policy != nil {
		wf = policyWorkflow(name, final.policy, final.rule, hardware)
		from = "Policy " + final.policy.Name + " rule " + final.rule.Name
	} else {
		if wf, err = ruleSetWorkflow(name, agentID, final.wrs, hardware); err != nil {
			journal.Log(ctx, "error converting enrollment workflow", "error", err)
			return status.Errorf(codes.Internal, "error converting enrollment workflow: %v", err)
		}
		from = "WorkflowRuleSet " + final.wrs.Name
	}
	addAttributes := final.rule.Config.AddAttributes
	if final.policy == nil {
		addAttributes = final.wrs.Spec.Workflow.AddAttributes
	}
	if addAttributes {
		// Add attributes to the Workflow as an annotation.
		if a, err := json.Marshal(attr); err == nil {
			ann := maps.Clone(wf.Annotations)
			if ann == nil {
				ann = make(map[string]string)
			}
			ann[constant.AttributesAnnotation] = string(a)
			wf.Annotations = ann
		} else {
			journal.Log(ctx, "error marshalling attributes to json", "error", err)
			log.Error(err, "error marshalling attributes to json")
		}
	}

	// TODO: without Hardware, query for a Hardware object with some corresponding value from the attributes.
	if err := h.AutoCapabilities.Enrollment.CreateWorkflow(ctx, wf); err != nil {
		if apierrors.IsAlreadyExists(err) {
			journal.Log(ctx, "workflow already exists", "workflow", name, "namespace", wf.Namespace)
			// The Workflow exists but isn't cached yet. That resolves itself, so it isn't an error.
			return status.Error(codes.FailedPrecondition, "existing workflow found")
		}
		journal.Log(ctx, "error creating enrollment workflow", "error", err)
		return errors.Join(ErrBackendWrite, status.Errorf(codes.Internal, "error creating enrollment workflow: %v", err))
	}
	journal.Log(ctx, "created enrollment Workflow", "namespace", wf.Namespace, "from", from)
	log.Info("created enrollment Workflow", "namespace", wf.Namespace, "from", from)

	return status.Error(codes.NotFound, "enrollment Workflow created, no Action available yet")
}

// bestRuleSet returns the WorkflowRuleSet that enrolls the Agent: the one matching the most patterns, then the
// first namespace and name. It is nil when none matches. wrs is sorted by namespace and name.
func (h *Handler) bestRuleSet(ctx context.Context, log logr.Logger, wrs []tinkerbell.WorkflowRuleSet, translated map[types.NamespacedName]bool, event []byte, hardware *v1alpha2.Hardware) *match {
	var best *match
	for _, wr := range wrs {
		if translated[types.NamespacedName{Namespace: wr.Namespace, Name: wr.Name}] {
			journal.Log(ctx, "skipping WorkflowRuleSet translated to a Policy", "workflowRuleSet", wr.Name, "namespace", wr.Namespace)
			continue
		}
		// The Workflow's owner reference to wr is only valid in wr's namespace.
		if ns := wr.Spec.Workflow.Namespace; ns != "" && ns != wr.Namespace { //nolint:staticcheck // read only to reject a mismatch until the field is removed
			journal.Log(ctx, "skipping WorkflowRuleSet whose spec.workflow.namespace is not its own namespace",
				"workflowRuleSet", wr.Name, "namespace", wr.Namespace, "workflowNamespace", ns)
			log.Info("skipping WorkflowRuleSet whose spec.workflow.namespace is not its own namespace",
				"workflowRuleSet", wr.Name, "namespace", wr.Namespace, "workflowNamespace", ns)
			continue
		}
		// A Workflow can only reference Hardware in its own namespace, and it is created in wr's.
		if hardware != nil && wr.Namespace != hardware.Namespace {
			journal.Log(ctx, "skipping WorkflowRuleSet outside the Hardware's namespace",
				"workflowRuleSet", wr.Name, "namespace", wr.Namespace, "hardwareNamespace", hardware.Namespace)
			log.Info("skipping WorkflowRuleSet outside the Hardware's namespace",
				"workflowRuleSet", wr.Name, "namespace", wr.Namespace, "hardwareNamespace", hardware.Namespace)
			continue
		}
		n, err := countMatches(wr.Spec.Rules, event)
		if err != nil {
			journal.Log(ctx, "error matching pattern", "workflowRuleSet", wr.Name, "namespace", wr.Namespace, "error", err)
			log.Error(err, "error matching pattern", "workflowRuleSet", wr.Name, "namespace", wr.Namespace)
			continue
		}
		if n > 0 && (best == nil || n > best.numMatches) {
			best = &match{wrs: wr, numMatches: n}
		}
	}
	return best
}

// bestPolicyRule returns the Policy rule that enrolls the Agent: the highest priority, then the first
// namespace, Policy and rule name. It is nil when none matches.
func (h *Handler) bestPolicyRule(ctx context.Context, log logr.Logger, policies []v1alpha2.Policy, event []byte, hardware *v1alpha2.Hardware) *match {
	var best *match
	for i := range policies {
		p := &policies[i]
		if p.Spec.WorkflowAutoCreation == nil {
			continue
		}
		for _, rule := range p.Spec.WorkflowAutoCreation.Rules {
			if !policyRuleApplies(ctx, log, p, rule, hardware) {
				continue
			}
			n, err := countMatches([]string{string(apiextensionsv1.JSON(rule.AttributesPattern).Raw)}, event)
			if err != nil {
				journal.Log(ctx, "error matching pattern", "policy", p.Name, "namespace", p.Namespace, "rule", rule.Name, "error", err)
				log.Error(err, "error matching pattern", "policy", p.Name, "namespace", p.Namespace, "rule", rule.Name)
				continue
			}
			if n == 0 {
				continue
			}
			if best == nil || policyRuleBefore(p, rule, best.policy, best.rule) {
				best = &match{policy: p, rule: rule, numMatches: n}
			}
		}
	}
	return best
}

// policyRuleBefore reports whether rule of p is chosen before rule b of q: the higher priority, then the
// first namespace, Policy name and rule name.
func policyRuleBefore(p *v1alpha2.Policy, rule v1alpha2.WorkflowRule, q *v1alpha2.Policy, b v1alpha2.WorkflowRule) bool {
	return cmp.Or(
		cmp.Compare(b.Priority, rule.Priority),
		cmp.Compare(p.Namespace, q.Namespace),
		cmp.Compare(p.Name, q.Name),
		cmp.Compare(rule.Name, b.Name),
	) < 0
}

// policyBeforeRuleSet reports whether the Policy rule of m is chosen before the WorkflowRuleSet of o: the
// higher priority, then, of equal priority, the first namespace and name. The number of patterns a
// WorkflowRuleSet matches counts only among WorkflowRuleSets.
func policyBeforeRuleSet(m, o *match) bool {
	return cmp.Or(
		cmp.Compare(o.priority(), m.priority()),
		cmp.Compare(m.policy.Namespace, o.wrs.Namespace),
		cmp.Compare(m.policy.Name, o.wrs.Name),
	) < 0
}

// policyWorkflow returns the Workflow a workflowAutoCreation rule of a Policy creates, in the Policy's
// namespace: its tasks run against the enrolling Agent's Hardware (the Agent is the Hardware's). A rule
// that is disabled holds the Workflow with the disabled annotation.
func policyWorkflow(name string, p *v1alpha2.Policy, rule v1alpha2.WorkflowRule, hardware *v1alpha2.Hardware) *v1alpha2.Workflow {
	cfg := rule.Config.DeepCopy()
	wf := &v1alpha2.Workflow{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: p.Namespace,
			Labels: map[string]string{
				"tinkerbell.org/auto-enrollment": "true",
			},
			OwnerReferences: []metav1.OwnerReference{
				{
					APIVersion: v1alpha2.GroupVersion.String(),
					Kind:       "Policy",
					Name:       p.Name,
					UID:        p.UID,
				},
			},
		},
		Spec: v1alpha2.WorkflowSpec{
			TaskInputs:     cfg.TaskInputs,
			References:     cfg.References,
			TimeoutSeconds: cfg.TimeoutSeconds,
		},
	}
	if pointerValue(cfg.Disabled) {
		wf.Annotations = map[string]string{
			engine.AnnotationDisabled: fmt.Sprintf("disabled by rule %s of Policy %s/%s", rule.Name, p.Namespace, p.Name),
		}
	}
	for _, t := range cfg.Tasks {
		wf.Spec.Tasks = append(wf.Spec.Tasks, v1alpha2.WorkflowTask{
			Name:           t.Name,
			Target:         v1alpha2.WorkflowTaskTarget{HardwareRef: &v1alpha2.SimpleReference{Name: hardware.Name}},
			TaskInputs:     t.TaskInputs,
			TimeoutSeconds: t.TimeoutSeconds,
			TaskRef:        t.TaskRef.DeepCopy(),
		})
	}
	return wf
}

// policyRuleApplies reports whether a workflowAutoCreation rule of p can enroll the Agent.
func policyRuleApplies(ctx context.Context, log logr.Logger, p *v1alpha2.Policy, rule v1alpha2.WorkflowRule, hardware *v1alpha2.Hardware) bool {
	// The Workflow's Tasks run on the Agent of a Hardware: an Agent without one would have to be a
	// Workflow-scoped Agent, which needs a WireGuard key the enrolling Agent does not have.
	if hardware == nil {
		journal.Log(ctx, "skipping Policy for an Agent without Hardware", "policy", p.Name, "namespace", p.Namespace)
		return false
	}
	// A Workflow can only reference Hardware in its own namespace.
	if p.Namespace != hardware.Namespace {
		journal.Log(ctx, "skipping Policy outside the Hardware's namespace", "policy", p.Name, "namespace", p.Namespace, "hardwareNamespace", hardware.Namespace)
		log.Info("skipping Policy outside the Hardware's namespace", "policy", p.Name, "namespace", p.Namespace, "hardwareNamespace", hardware.Namespace)
		return false
	}
	if len(rule.Config.Tasks) == 0 {
		journal.Log(ctx, "skipping Policy rule without tasks", "policy", p.Name, "namespace", p.Namespace, "rule", rule.Name)
		return false
	}
	return true
}

// policyMatchEvent returns the Agent attributes as the patterns of a Policy rule are matched against: the
// Attributes record, as the server writes it to status.attributes.inBand.
func policyMatchEvent(attr *data.AgentAttributes) ([]byte, error) {
	if attr == nil {
		return nil, nil
	}
	inBand := inBandAttributesFromAgent(attr)
	inBand.PruneEmpty()
	b, err := json.Marshal(inBand)
	if err != nil {
		return nil, fmt.Errorf("error marshalling attributes to json: %w", err)
	}
	return b, nil
}

// ruleSetWorkflow returns the Workflow a WorkflowRuleSet creates: the v1alpha1 Workflow it created before,
// stored exactly as the conversion webhook would store it. It runs the Template in v1alpha1 compatibility
// mode, or is rewritten onto the Template's Tasks by the Tink controller.
func ruleSetWorkflow(name, agentID string, wrs tinkerbell.WorkflowRuleSet, hardware *v1alpha2.Hardware) (*v1alpha2.Workflow, error) {
	awf := &tinkerbell.Workflow{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: wrs.Namespace,
			Labels: map[string]string{
				"tinkerbell.org/auto-enrollment": "true",
			},
			// Not wrs.APIVersion and wrs.Kind: only a cache fills in TypeMeta, so a
			// WorkflowRuleSet read any other way would give the Workflow an owner reference with neither.
			OwnerReferences: []metav1.OwnerReference{
				{
					APIVersion: tinkerbell.GroupVersion.String(),
					Kind:       "WorkflowRuleSet",
					Name:       wrs.Name,
					UID:        wrs.UID,
				},
			},
		},
		Spec: tinkerbell.WorkflowSpec{
			TemplateRef: wrs.Spec.Workflow.Template.Ref,
			Disabled:    wrs.Spec.Workflow.Disabled,
			HardwareMap: map[string]string{wrs.Spec.Workflow.Template.AgentValue: agentID},
		},
	}
	if hardware != nil {
		awf.Spec.HardwareRef = hardware.Name
	}
	maps.Copy(awf.Spec.HardwareMap, wrs.Spec.Workflow.Template.KVs)

	wf := &v1alpha2.Workflow{}
	if err := awf.ConvertTo(wf); err != nil {
		return nil, err
	}
	return wf, nil
}

// matchEvent returns the Agent attributes as the event patterns are matched against.
func matchEvent(attr *data.AgentAttributes) ([]byte, error) {
	if attr == nil {
		return nil, nil
	}
	b, err := json.Marshal(attr)
	if err != nil {
		return nil, fmt.Errorf("error marshalling attributes to json: %w", err)
	}
	return b, nil
}

// countMatches returns how many of patterns match event.
func countMatches(patterns []string, event []byte) (int, error) {
	q, _ := quamina.New() // errors are ignored because they can only happen when passing in options.
	for idx, r := range patterns {
		if err := q.AddPattern(fmt.Sprintf("pattern-%v", idx), r); err != nil {
			// TODO: pattern checking should be done before this. Maybe when a CRD is created.
			return 0, fmt.Errorf("error adding Workflow matching pattern: %v err: %w", fmt.Sprintf("pattern-%v", idx), err)
		}
	}
	matches, err := q.MatchesForEvent(event)
	if err != nil {
		return 0, fmt.Errorf("error matching pattern: %w", err)
	}
	return len(matches), nil
}
