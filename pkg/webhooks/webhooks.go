// Package webhooks holds what the API server asks Tinkerbell about an object of its API before it
// stores it or serves it in another version: the validation of each kind, and the conversion of the
// kinds that have more than one version.
//
// A validation here rejects what a CRD schema cannot express and what Tinkerbell would fail on
// anyway once it used the object: a template that does not parse, a pattern that does not compile, a
// MAC address two Hardware have. The API server gets the error where Tinkerbell would otherwise only
// log it. Nothing is defaulted: a default that the schema cannot carry would make an object differ
// between a cluster that has these webhooks and one that does not, which is one where Tinkerbell
// installs its CRDs itself.
//
// The types are registered with a manager by the command (setupWebhooks), with
// ctrl.NewWebhookManagedBy. They are not methods of the API types: the API is a module of its own
// that its clients import, and it does not depend on a manager.
//
// The kubebuilder:webhook markers of this package are what `make manifests` generates the
// ValidatingWebhookConfiguration of the Helm chart from (helm/tinkerbell/files/webhooks). Each names
// the resource alone, not its status: Tinkerbell writes the status of its objects itself, and those
// writes must not depend on a webhook that Tinkerbell serves.
package webhooks

import (
	"errors"

	"github.com/tinkerbell/tinkerbell/pkg/template/render"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/validation/field"
)

// invalid returns the error of an object that errs rejects, nil when there are none.
func invalid(gk schema.GroupKind, name string, errs field.ErrorList) error {
	if len(errs) == 0 {
		return nil
	}
	return apierrors.NewInvalid(gk, name, errs)
}

// templateErrors returns err, which a check of the templates of an object returned, as errors of
// its fields.
func templateErrors(err error) field.ErrorList {
	if err == nil {
		return nil
	}
	path := field.NewPath("spec")
	var fieldErr *render.FieldError
	if errors.As(err, &fieldErr) {
		// The path the renderer gives is the whole path of the field, dots and indexes included.
		path = field.NewPath(fieldErr.Path)
		err = fieldErr.Err
	}
	// The value is left out: it is the template, which the error quotes where it matters.
	return field.ErrorList{field.Invalid(path, field.OmitValueType{}, err.Error())}
}
