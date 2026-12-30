package convert

import (
	"errors"
	"fmt"
	"testing"

	"k8s.io/apimachinery/pkg/conversion"
)

// converterScope stands in for the scope a converter (a runtime.Scheme) hands to conversion functions.
type converterScope struct {
	meta      *conversion.Meta
	converted int
}

func (c *converterScope) Convert(_, _ any) error { c.converted++; return nil }
func (c *converterScope) Meta() *conversion.Meta { return c.meta }

func TestNamespace(t *testing.T) {
	tests := map[string]struct {
		scope conversion.Scope
		want  string
		known bool
	}{
		"no scope":             {},
		"the converter's":      {scope: &converterScope{}},
		"without a converter":  {scope: WithNamespace(nil, "tink"), want: "tink", known: true},
		"over the converter's": {scope: WithNamespace(&converterScope{}, "tink"), want: "tink", known: true},
		"the cluster scope":    {scope: WithNamespace(nil, ""), known: true},
		"the innermost wins":   {scope: WithNamespace(WithNamespace(nil, "outer"), "inner"), want: "inner", known: true},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			got, known := Namespace(tt.scope)
			if got != tt.want || known != tt.known {
				t.Errorf("Namespace() = %q, %v, want %q, %v", got, known, tt.want, tt.known)
			}
		})
	}
}

// A scope with a namespace is still the converter's scope to the conversion functions it is passed to.
func TestWithNamespaceKeepsTheConverter(t *testing.T) {
	parent := &converterScope{meta: &conversion.Meta{Context: "ctx"}}
	s := WithNamespace(parent, "tink")
	if err := s.Convert(new(int), new(int)); err != nil || parent.converted != 1 {
		t.Errorf("Convert() = %v, the converter was called %d times", err, parent.converted)
	}
	if s.Meta() != parent.meta {
		t.Errorf("Meta() = %+v, want the converter's", s.Meta())
	}
}

// Conversion functions are also called directly, without a converter: ConvertTo and ConvertFrom do.
func TestWithNamespaceWithoutAConverter(t *testing.T) {
	s := WithNamespace(nil, "tink")
	if err := s.Convert(new(int), new(int)); err == nil {
		t.Error("Convert() without a converter returned no error")
	}
	if s.Meta() == nil {
		t.Error("Meta() = nil")
	}
}

func TestNotConvertible(t *testing.T) {
	err := NotConvertible("provider %q has no v1alpha2 name", "x")
	if !IsNotConvertible(err) || !IsNotConvertible(fmt.Errorf("translating: %w", err)) {
		t.Errorf("IsNotConvertible(%v) = false", err)
	}
	var nc NotConvertibleError
	if !errors.As(err, &nc) || nc.Reason != `provider "x" has no v1alpha2 name` {
		t.Errorf("reason = %q", nc.Reason)
	}
	if IsNotConvertible(errors.New("another error")) || IsNotConvertible(nil) {
		t.Error("IsNotConvertible() = true for an error that is not one")
	}
}
