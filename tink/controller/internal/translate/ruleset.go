package translate

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/tinkerbell/tinkerbell/api/conversion"
	v1alpha1 "github.com/tinkerbell/tinkerbell/api/v1alpha1/tinkerbell"
	v1alpha2 "github.com/tinkerbell/tinkerbell/api/v1alpha2/tinkerbell"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

// RuleSetReconciler replaces each WorkflowRuleSet with a Policy: a Policy of the
// same name that creates the same Workflows by running the Tasks of the rule
// set's Template. Once that Policy exists and is annotated with the rule set's
// name (conversion.AnnotationWorkflowRuleSet), the rule set is deleted, so that
// in the end no WorkflowRuleSet remains. The rule set does not own the Policy,
// and the Workflows it created stay, without their owner reference to it.
//
// A rule set that cannot be replaced stays, annotated with the reason, and
// keeps creating Workflows as before: one that does not translate, or one whose
// name a Policy without the annotation has, which is somebody's and is left as
// it is. A rule set that is created again, e.g. by the manifests it came from,
// is translated into the Policy that follows it and deleted again.
type RuleSetReconciler struct {
	client   client.Client
	recorder events.EventRecorder
}

// NewRuleSetReconciler returns a RuleSetReconciler.
func NewRuleSetReconciler(c client.Client, recorder events.EventRecorder) *RuleSetReconciler {
	return &RuleSetReconciler{client: c, recorder: recorder}
}

// SetupWithManager registers the reconciler, for WorkflowRuleSets, the Policies
// that follow them or have their name, and the Templates they use. templates
// says whether the Template kind is installed: without it there are no
// Templates to watch, and a rule set uses the Tasks that replaced its Template.
func (r *RuleSetReconciler) SetupWithManager(mgr ctrl.Manager, opts controller.Options, templates bool) error {
	b := ctrl.NewControllerManagedBy(mgr).
		Named("workflowruleset-translation").
		WithOptions(opts).
		For(&v1alpha1.WorkflowRuleSet{}).
		Watches(&v1alpha2.Policy{}, handler.EnqueueRequestsFromMapFunc(ruleSetOfPolicy))
	if templates {
		b = b.Watches(&v1alpha1.Template{}, handler.EnqueueRequestsFromMapFunc(r.ruleSetsUsing))
	}
	return b.Complete(r)
}

// ruleSetOfPolicy returns the rule sets a change of the Policy obj matters to: the one it follows, and
// the one of its name, which a Policy that does not follow it keeps from being replaced until the
// Policy is deleted, renamed or annotated.
func ruleSetOfPolicy(_ context.Context, obj client.Object) []reconcile.Request {
	policy, ok := obj.(*v1alpha2.Policy)
	if !ok {
		return nil
	}
	reqs := []reconcile.Request{{NamespacedName: client.ObjectKeyFromObject(policy)}}
	if name := conversion.PolicyRuleSet(policy); name != "" && name != policy.Name {
		reqs = append(reqs, reconcile.Request{NamespacedName: types.NamespacedName{Namespace: policy.Namespace, Name: name}})
	}
	return reqs
}

// ruleSetsUsing returns the rule sets that use the Template obj.
func (r *RuleSetReconciler) ruleSetsUsing(ctx context.Context, obj client.Object) []reconcile.Request {
	list := &v1alpha1.WorkflowRuleSetList{}
	if err := r.client.List(ctx, list, client.InNamespace(obj.GetNamespace())); err != nil {
		ctrl.LoggerFrom(ctx).Error(err, "listing WorkflowRuleSets using a Template", "template", obj.GetName())
		return nil
	}
	var reqs []reconcile.Request
	for _, rs := range list.Items {
		if rs.Spec.Workflow.Template.Ref == obj.GetName() {
			reqs = append(reqs, reconcile.Request{NamespacedName: types.NamespacedName{Namespace: rs.Namespace, Name: rs.Name}})
		}
	}
	return reqs
}

// +kubebuilder:rbac:groups=tinkerbell.org,resources=workflowrulesets,verbs=get;list;watch;patch;delete
// +kubebuilder:rbac:groups=tinkerbell.org,resources=policies,verbs=get;list;watch;create;update;delete
// +kubebuilder:rbac:groups=tinkerbell.org,resources=workflows,verbs=get;list;watch;patch

// Reconcile translates a WorkflowRuleSet to a Policy and then deletes the rule
// set. A rule set that cannot be replaced is annotated with the reason, and no
// Policy follows it.
func (r *RuleSetReconciler) Reconcile(ctx context.Context, req reconcile.Request) (reconcile.Result, error) {
	rs := &v1alpha1.WorkflowRuleSet{}
	if err := r.client.Get(ctx, req.NamespacedName, rs); err != nil {
		return reconcile.Result{}, client.IgnoreNotFound(err)
	}
	if !rs.DeletionTimestamp.IsZero() {
		return reconcile.Result{}, nil
	}

	err := r.translate(ctx, rs)
	if err != nil && !IsNotTranslated(err) {
		return reconcile.Result{}, err
	}
	if err == nil {
		// The Workflows the rule set created name it as their owner. They outlive it: a Workflow that is
		// gone makes its Agent enroll again.
		if err := release(ctx, r.client, rs, &v1alpha2.WorkflowList{}); err != nil {
			return reconcile.Result{}, err
		}
		if err := deleteReplaced(ctx, r.client, rs); err != nil {
			return reconcile.Result{}, err
		}
		ctrl.LoggerFrom(ctx).Info("deleted WorkflowRuleSet, replaced by the v1alpha2 Policy of its name")
		return reconcile.Result{}, nil
	}
	reason := err.Error()
	if derr := r.deletePolicy(ctx, rs); derr != nil {
		return reconcile.Result{}, derr
	}
	changed, perr := setTranslationAnnotation(ctx, r.client, rs, reason)
	if perr != nil {
		return reconcile.Result{}, perr
	}
	if changed {
		ctrl.LoggerFrom(ctx).Info("WorkflowRuleSet has no v1alpha2 Policy and is kept; it creates v1alpha1 compatibility mode Workflows", "reason", reason)
		r.recorder.Eventf(rs, nil, corev1.EventTypeWarning, reasonTranslationFailed, "TranslateToPolicy", "not translated to a v1alpha2 Policy: %s", reason)
	}
	return reconcile.Result{}, nil
}

func (r *RuleSetReconciler) translate(ctx context.Context, rs *v1alpha1.WorkflowRuleSet) error {
	// The Tink server skips such rule sets; a Policy would enable them.
	if ns := rs.Spec.Workflow.Namespace; ns != "" && ns != rs.Namespace { //nolint:staticcheck // read only to refuse a mismatch until the field is removed
		return notTranslated("spec.workflow.namespace %q is not the rule set's namespace", ns)
	}
	conv, tpl, err := r.template(ctx, rs)
	if err != nil {
		return err
	}
	if conv == nil {
		// Neither the Template nor Tasks that replaced it. A Policy that follows the rule set
		// stays: there is nothing that says it is wrong, so it replaces the rule set as it is.
		if following, ferr := r.followingPolicy(ctx, rs); ferr != nil || following != nil {
			return ferr
		}
		return notTranslated("template %q not found", rs.Spec.Workflow.Template.Ref)
	}
	policy, err := conversion.WorkflowRuleSetToPolicy(rs, conv)
	if err != nil {
		return err
	}
	if tpl != nil {
		// The Policy's Workflows run the Template's Tasks.
		if _, err := EnsureTemplateTasks(ctx, r.client, tpl, conv); err != nil {
			return err
		}
	}
	spec, err := storedPolicySpec(policy.Spec)
	if err != nil {
		return fmt.Errorf("encoding the policy of rule set %s/%s: %w", rs.Namespace, rs.Name, err)
	}
	policy.Spec = spec
	followed, err := ensureFollowing(ctx, r.client, policy, &v1alpha2.Policy{}, follows(rs), func(existing, want *v1alpha2.Policy) bool {
		// A Policy translated before Policies followed by annotation is owned by its rule set.
		changed := conversion.DropWorkflowRuleSetOwner(existing)
		if !equality.Semantic.DeepEqual(existing.Spec, want.Spec) {
			existing.Spec = want.Spec
			changed = true
		}
		if !hasAnnotations(existing, want.Annotations) {
			existing.Annotations = mergeAnnotations(existing.Annotations, want.Annotations)
			changed = true
		}
		return changed
	})
	if err != nil {
		return err
	}
	if !followed {
		// Somebody's Policy: deleting the rule set for it would swap the rule set's rules for theirs.
		return notTranslated("policy %q already exists and was not translated from this rule set; delete the policy, or annotate it %s=%s to have the translation replace it",
			policy.Name, conversion.AnnotationWorkflowRuleSet, rs.Name)
	}
	return nil
}

// template returns the conversion of the Template rs names: of the Template, which is returned too,
// or once that is replaced by its Tasks, of what they hold of it. Both are nil when there is neither.
func (r *RuleSetReconciler) template(ctx context.Context, rs *v1alpha1.WorkflowRuleSet) (*conversion.TemplateConversion, *v1alpha1.Template, error) {
	name := rs.Spec.Workflow.Template.Ref
	tpl := &v1alpha1.Template{}
	err := r.client.Get(ctx, types.NamespacedName{Namespace: rs.Namespace, Name: name}, tpl)
	if err == nil {
		conv, err := ConvertTemplate(tpl)
		return conv, tpl, err
	}
	// No match: the Template CRD was removed, with every Template.
	if !apierrors.IsNotFound(err) && !meta.IsNoMatchError(err) {
		return nil, nil, fmt.Errorf("getting template %s/%s: %w", rs.Namespace, name, err)
	}
	conv, _, err := TemplateFromTasks(ctx, r.client, rs.Namespace, name)
	return conv, nil, err
}

// follows returns whether a Policy follows rs.
func follows(rs *v1alpha1.WorkflowRuleSet) func(*v1alpha2.Policy) bool {
	return func(policy *v1alpha2.Policy) bool { return conversion.PolicyRuleSet(policy) == rs.Name }
}

// followingPolicy returns the Policy that follows rs, or nil if none does.
func (r *RuleSetReconciler) followingPolicy(ctx context.Context, rs *v1alpha1.WorkflowRuleSet) (*v1alpha2.Policy, error) {
	policy := &v1alpha2.Policy{}
	if err := r.client.Get(ctx, types.NamespacedName{Namespace: rs.Namespace, Name: rs.Name}, policy); err != nil {
		return nil, client.IgnoreNotFound(err)
	}
	if !follows(rs)(policy) {
		return nil, nil
	}
	return policy, nil
}

// storedPolicySpec returns s as the API server stores it. Its patterns hold raw JSON, which the rule set's
// rules give as they were written; the API server stores it compacted, with object keys sorted, so a Policy
// compares equal to its translation once stored.
func storedPolicySpec(s v1alpha2.PolicySpec) (v1alpha2.PolicySpec, error) {
	b, err := json.Marshal(s)
	if err != nil {
		return s, err
	}
	var doc any
	if err := json.Unmarshal(b, &doc); err != nil {
		return s, err
	}
	if b, err = json.Marshal(doc); err != nil {
		return s, err
	}
	var out v1alpha2.PolicySpec
	if err := json.Unmarshal(b, &out); err != nil {
		return s, err
	}
	return out, nil
}

// deletePolicy deletes the Policy that follows rs, if one does.
func (r *RuleSetReconciler) deletePolicy(ctx context.Context, rs *v1alpha1.WorkflowRuleSet) error {
	policy, err := r.followingPolicy(ctx, rs)
	if err != nil || policy == nil {
		return err
	}
	if err := r.client.Delete(ctx, policy); client.IgnoreNotFound(err) != nil {
		return fmt.Errorf("deleting policy %s/%s: %w", policy.Namespace, policy.Name, err)
	}
	return nil
}
