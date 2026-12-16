// Package conversion holds what Tinkerbell components need besides the conversions of the API types
// themselves, which the v1alpha1 types implement (ConvertTo and ConvertFrom, with v1alpha2 as the hub):
// the v1alpha2 translations of the kinds only v1alpha1 has (Template, WorkflowRuleSet and the bmc
// Machine), and helpers for reading objects that were created through v1alpha1.
package conversion

import (
	"github.com/tinkerbell/tinkerbell/api/internal/convert"
	bmcv1 "github.com/tinkerbell/tinkerbell/api/v1alpha1/bmc"
	v1alpha1 "github.com/tinkerbell/tinkerbell/api/v1alpha1/tinkerbell"
)

// Annotations the conversions between v1alpha1 and v1alpha2 set.
const (
	// AnnotationV1Alpha1 is set on v1alpha2 objects converted from v1alpha1. It holds
	// the v1alpha1 data the object was converted from, so that it converts back to
	// the same v1alpha1 object.
	AnnotationV1Alpha1 = convert.AnnotationV1Alpha1
	// AnnotationV1Alpha2 is set on v1alpha1 objects converted from v1alpha2. It holds
	// the v1alpha2 data the object was converted from.
	AnnotationV1Alpha2 = convert.AnnotationV1Alpha2
	// AnnotationMachine names the bmc Machine a Job converted from v1alpha1 runs against.
	AnnotationMachine = bmcv1.AnnotationMachine
	// AnnotationTemplate names the Template a Workflow converted from v1alpha1 renders its Tasks from.
	AnnotationTemplate = v1alpha1.AnnotationTemplate
)
