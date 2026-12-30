package convert

import (
	"errors"

	"k8s.io/apimachinery/pkg/conversion"
)

// namespaced is a conversion scope that knows the namespace of the object being converted.
type namespaced struct {
	parent    conversion.Scope
	namespace string
}

// WithNamespace returns s extended with the namespace of the object that is being converted. s may be nil.
//
// A conversion function receives the value it converts, and not the object that value is a part of.
// Some need that object's namespace: v1alpha1 references name a namespace and v1alpha2 references are
// in the namespace of the object that holds them. The conversion function of the object passes its
// namespace down through the scope, and the functions of its parts read it with Namespace.
func WithNamespace(s conversion.Scope, namespace string) conversion.Scope {
	return namespaced{parent: s, namespace: namespace}
}

// Namespace returns the namespace of the object that is being converted. It reports false when the
// scope does not hold one: the conversion was called on a part of an object, without the object.
func Namespace(s conversion.Scope) (string, bool) {
	n, ok := s.(namespaced)
	return n.namespace, ok
}

func (n namespaced) Convert(src, dest any) error {
	if n.parent == nil {
		return errors.New("converting without a converter")
	}
	return n.parent.Convert(src, dest)
}

func (n namespaced) Meta() *conversion.Meta {
	if n.parent == nil {
		return &conversion.Meta{}
	}
	return n.parent.Meta()
}
