package webhooks

import (
	"context"
	"encoding/json"
	"fmt"

	v1alpha2 "github.com/tinkerbell/tinkerbell/api/v1alpha2/tinkerbell"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/validation/field"
	"quamina.net/go/quamina"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"
)

// Policy validates Policies: the patterns of the rules compile.
//
// The schema of a Policy keeps a Quamina pattern as it is written and compiles nothing. Tinkerbell
// compiles the pattern of a Workflow auto-creation rule when an Agent enrolls, and a rule whose
// pattern does not compile then matches no Agent, which only the log says. A reference-access rule
// that does not compile withholds every reference it is evaluated for. Both are known when the Policy
// is written, so it is rejected then:
//
//   - the attributesPattern of a Workflow auto-creation rule, a whole pattern;
//   - the namePattern of the source and the reference of a reference-access rule, the alternatives of
//     the name field;
//   - their labelSelector, by the rules of a Kubernetes label selector.
//
// Whether a pattern names a field that exists is not checked: a field that does not exist matches
// nothing, and that is a pattern Quamina accepts.
//
// On an update the spec is checked when the update changes it, so that a Policy that was written
// before this validation existed can still have its metadata written.
type Policy struct{}

var _ admission.Validator[*v1alpha2.Policy] = &Policy{}

// +kubebuilder:webhook:verbs=create;update,path=/validate-tinkerbell-org-v1alpha2-policy,mutating=false,failurePolicy=fail,matchPolicy=Equivalent,groups=tinkerbell.org,resources=policies,versions=v1alpha2,name=validation.policy.tinkerbell.org,sideEffects=None,admissionReviewVersions=v1

// ValidateCreate implements admission.Validator.
func (*Policy) ValidateCreate(_ context.Context, policy *v1alpha2.Policy) (admission.Warnings, error) {
	return nil, validatePolicy(policy)
}

// ValidateUpdate implements admission.Validator.
func (*Policy) ValidateUpdate(_ context.Context, oldPolicy, newPolicy *v1alpha2.Policy) (admission.Warnings, error) {
	if equality.Semantic.DeepEqual(oldPolicy.Spec, newPolicy.Spec) {
		return nil, nil
	}
	return nil, validatePolicy(newPolicy)
}

// ValidateDelete implements admission.Validator.
func (*Policy) ValidateDelete(context.Context, *v1alpha2.Policy) (admission.Warnings, error) {
	return nil, nil
}

func validatePolicy(policy *v1alpha2.Policy) error {
	var errs field.ErrorList
	spec := field.NewPath("spec")
	if auto := policy.Spec.WorkflowAutoCreation; auto != nil {
		for i, rule := range auto.Rules {
			path := spec.Child("workflowAutoCreation", "rules").Index(i).Child("attributesPattern")
			if err := compilePattern(string(apiextensionsv1.JSON(rule.AttributesPattern).Raw)); err != nil {
				errs = append(errs, field.Invalid(path, field.OmitValueType{}, err.Error()))
			}
		}
	}
	if access := policy.Spec.ReferenceAccess; access != nil {
		for i, rule := range access.Rules {
			path := spec.Child("referenceAccess", "rules").Index(i)
			errs = append(errs, validateMatcher(path.Child("source", "match"), rule.Source.Match)...)
			errs = append(errs, validateMatcher(path.Child("reference", "match"), rule.Reference.Match)...)
		}
	}
	return invalid(v1alpha2.GroupVersion.WithKind("Policy").GroupKind(), policy.Name, errs)
}

// validateMatcher checks the name pattern and the label selector of a matcher.
func validateMatcher(path *field.Path, m v1alpha2.Matcher) field.ErrorList {
	var errs field.ErrorList
	if len(m.NamePattern) > 0 {
		// The alternatives of one field: a pattern once they are those of the name field.
		pattern, err := json.Marshal(map[string]v1alpha2.FieldPattern{"name": m.NamePattern})
		if err == nil {
			err = compilePattern(string(pattern))
		}
		if err != nil {
			errs = append(errs, field.Invalid(path.Child("namePattern"), field.OmitValueType{}, err.Error()))
		}
	}
	if m.LabelSelector != nil {
		if _, err := metav1.LabelSelectorAsSelector(m.LabelSelector); err != nil {
			errs = append(errs, field.Invalid(path.Child("labelSelector"), field.OmitValueType{}, err.Error()))
		}
	}
	return errs
}

// compilePattern compiles pattern as Tinkerbell does when it matches with it.
func compilePattern(pattern string) error {
	q, err := quamina.New()
	if err != nil {
		return fmt.Errorf("creating the pattern matcher: %w", err)
	}
	if err := q.AddPattern("pattern", pattern); err != nil {
		return fmt.Errorf("the Quamina pattern does not compile: %w", err)
	}
	return nil
}
