package tinkerbell

import (
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// +kubebuilder:object:root=true
// +kubebuilder:metadata:labels=clusterctl.cluster.x-k8s.io=
// +kubebuilder:metadata:labels=clusterctl.cluster.x-k8s.io/move=
// +kubebuilder:resource:path=policies,scope=Namespaced,categories=tinkerbell,shortName=pol,singular=policy
// +kubebuilder:storageversion

// Policy is the Schema for the Tinkerbell Policy API.
type Policy struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec PolicySpec `json:"spec,omitempty"`
}

// +kubebuilder:object:root=true

// PolicyList contains a list of Policies.
type PolicyList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`

	Items []Policy `json:"items"`
}

// PolicySpec defines the desired state of all Policies.
type PolicySpec struct {
	// WorkflowAutoCreation defines rules for creating a Workflow from an eligible match.
	// +optional
	WorkflowAutoCreation *WorkflowAutoCreationRules `json:"workflowAutoCreation,omitempty"`

	// ReferenceAccess defines rules for allowing or denying access to references.
	// +optional
	ReferenceAccess *ReferenceAccessRules `json:"referenceAccess,omitempty"`
}

// WorkflowAutoCreationRules contains rules that can create Workflows from Agent attributes.
type WorkflowAutoCreationRules struct {
	// Rules contains the named Workflow auto-creation rules.
	// +required
	// +listType=map
	// +listMapKey=name
	Rules []WorkflowRule `json:"rules"`
}

// WorkflowRule defines a rule for creating a Workflow from matching Agent attributes.
type WorkflowRule struct {
	// Name identifies the rule within this Policy.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=63
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`
	// +required
	Name string `json:"name"`

	// AttributesPattern is a complete Quamina pattern matched against the Agent Attributes record.
	// It has object shape; paths address Attributes directly. Native Quamina fields combine with AND
	// and leaf alternatives combine with OR. This field is structurally preserved and not compiled
	// until consumed. Attribute-path correctness and Quamina operator validity are outside CRD validation.
	// +required
	AttributesPattern AttributesPattern `json:"attributesPattern"`

	// Config is used to create one Workflow when this rule wins selection.
	// +required
	Config WorkflowConfig `json:"config"`

	// Priority determines which eligible rule wins. Omitted means zero, and higher values win.
	// Selection among equal priorities uses namespace, Policy name, and rule name in ascending order.
	// Selection depends only on priority and those identity fields. The winner creates one Workflow
	// from Config in the Policy's namespace; no match creates nothing. This field is optional and
	// has no API-server default.
	// +optional
	Priority int32 `json:"priority,omitempty"`
}

// AttributesPattern is a Quamina pattern matched against an Agent's Attributes.
// Field names follow Attributes, but a list in Attributes is written as an object,
// because a pattern field matches when any element of the list matches. For example,
// {"networkInterfaces": {"ports": {"mac": [{"wildcard": "*"}]}}} matches any Agent with a MAC address.
// Field names aren't validated; a misspelled field never matches.
//
// +kubebuilder:validation:Type=object
// +kubebuilder:pruning:PreserveUnknownFields
type AttributesPattern apiextensionsv1.JSON

// MarshalJSON returns the JSON that p holds.
func (p AttributesPattern) MarshalJSON() ([]byte, error) {
	return apiextensionsv1.JSON(p).MarshalJSON()
}

// UnmarshalJSON sets p to hold data.
func (p *AttributesPattern) UnmarshalJSON(data []byte) error {
	return (*apiextensionsv1.JSON)(p).UnmarshalJSON(data)
}

// ReferenceAccessRules contains rules that decide access to Kubernetes objects referenced by Tinkerbell objects.
// Future consumers evaluate rules for the source kind across all Policies in the source object's namespace.
// Both source and reference matches must succeed. Any matching Deny denies access; otherwise any
// matching Allow allows access; otherwise access is denied. Rule order and priority have no meaning.
// If required metadata cannot be obtained or evaluation or Quamina compilation fails, withhold the
// reference and return a resolution error. An error is indeterminate, not a nonmatch.
type ReferenceAccessRules struct {
	// Rules contains the named reference-access rules.
	// +required
	// +listType=map
	// +listMapKey=name
	Rules []ReferenceAccessRule `json:"rules"`
}

// ReferenceAccessRule defines whether a source object may access a referenced Kubernetes object.
type ReferenceAccessRule struct {
	// Name identifies the rule within this Policy.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=63
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`
	// +required
	Name string `json:"name"`

	// Effect determines whether a matching rule allows or denies access.
	// +kubebuilder:validation:Enum=Allow;Deny
	// +required
	Effect Effect `json:"effect"`

	// Source identifies the kind and metadata match for the object making the reference.
	// +required
	Source ReferenceSource `json:"source"`

	// Reference identifies the referenced Kubernetes resource and metadata match.
	// +required
	Reference ReferenceMatcher `json:"reference"`
}

// Effect determines the decision of a reference-access rule.
// +kubebuilder:validation:Enum=Allow;Deny
type Effect string

const (
	// EffectAllow allows access when the rule matches.
	EffectAllow Effect = "Allow"
	// EffectDeny denies access when the rule matches.
	EffectDeny Effect = "Deny"
)

// ReferenceSource identifies the kind of object making a reference and its metadata matcher.
type ReferenceSource struct {
	// Kind identifies the source object kind.
	// +kubebuilder:validation:Enum=Hardware;Task;Workflow
	// +required
	Kind SourceKind `json:"kind"`

	// Match matches the source object's metadata.
	// +required
	Match Matcher `json:"match"`
}

// SourceKind identifies a kind of Tinkerbell object that may make a reference.
// +kubebuilder:validation:Enum=Hardware;Task;Workflow
type SourceKind string

const (
	// SourceKindHardware identifies a Hardware source.
	SourceKindHardware SourceKind = "Hardware"
	// SourceKindTask identifies a Task source.
	SourceKindTask SourceKind = "Task"
	// SourceKindWorkflow identifies a Workflow source.
	SourceKindWorkflow SourceKind = "Workflow"
)

// ReferenceMatcher identifies a Kubernetes resource and matches the referenced object's metadata.
type ReferenceMatcher struct {
	// Group is the Kubernetes API group. Omitted or empty means the core API group.
	// +optional
	Group string `json:"group,omitempty"`

	// Version is the exact Kubernetes API version.
	// +kubebuilder:validation:MinLength=1
	// +required
	Version string `json:"version"`

	// Resource is the exact plural Kubernetes resource name.
	// +kubebuilder:validation:MinLength=1
	// +required
	Resource string `json:"resource"`

	// Match matches the referenced object's metadata.
	// +required
	Match Matcher `json:"match"`
}

// Matcher matches object metadata by name and/or labels.
// Both supplied fields combine with AND. Name alternatives combine with OR.
// The label selector uses Kubernetes selector semantics.
//
// +kubebuilder:validation:MinProperties=1
type Matcher struct {
	// NamePattern is an optional nonempty array of Quamina field-value alternatives.
	// It is a partial field pattern; consumers wrap it in an object with the name field before
	// compilation. Literal strings and Quamina operator objects may be mixed. The array shape and
	// JSON values are preserved; name-path and Quamina compilation are consumer responsibilities.
	// +optional
	// +listType=atomic
	// +kubebuilder:validation:MinItems=1
	NamePattern FieldPattern `json:"namePattern,omitempty"`

	// LabelSelector uses Kubernetes label-selector semantics. An explicit empty selector matches
	// every object within the rule's kind, resource, and namespace scope.
	// +optional
	LabelSelector *metav1.LabelSelector `json:"labelSelector,omitempty"`
}

// WorkflowConfig defines the Workflow to be created, in the Policy's namespace, when a rule matches.
type WorkflowConfig struct {
	// AddAttributes indicates if the Agent attributes should be added as an Annotation in the created Workflow.
	// +optional
	AddAttributes bool `json:"addAttributes,omitempty"`

	// Disabled, when true, creates the Workflow with the tinkerbell.org/disabled annotation, so it
	// doesn't start until the annotation is removed. Unset is equivalent to false.
	// +optional
	Disabled *bool `json:"disabled,omitempty"`

	// TaskInputs here apply to every Task in the created Workflow.
	// They map to the WorkflowSpec's TaskInputs.
	TaskInputs `json:",inline"`

	// References are dynamic and defined by the user.
	// These will be available to use in Actions as template dot notation.
	//
	// For example, given the following reference:
	//
	// References:
	//   config:
	//     name: my-config
	//     resource: configmaps
	//     version: v1
	//
	// The following Action template string can be used access the reference:
	//
	// {{ .references.config.data.my-key }}
	//
	// +optional
	References map[string]Reference `json:"references,omitempty"`

	// TimeoutSeconds is how long the created Workflow may run before it fails.
	// It maps to WorkflowSpec.TimeoutSeconds.
	// +kubebuilder:validation:Minimum=1
	// +optional
	TimeoutSeconds *int64 `json:"timeoutSeconds,omitempty"`

	// Tasks defines the Tasks created in the Workflow.
	// +listType=map
	// +listMapKey=name
	// +kubebuilder:validation:MaxItems=32
	Tasks []WorkflowTaskConfig `json:"tasks,omitempty"`
}

// WorkflowTaskConfig defines a Workflow Task for auto-created Workflows.
type WorkflowTaskConfig struct {
	// Name identifies the Workflow Task within the created Workflow. It must be unique among the Workflow's Tasks.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=63
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`
	// +required
	Name string `json:"name"`

	// TaskInputs here apply only to this Workflow Task.
	// They map to the WorkflowTask's TaskInputs.
	TaskInputs `json:",inline"`

	// TimeoutSeconds is how long this Workflow Task may run before it fails.
	// It maps to WorkflowTask.TimeoutSeconds.
	// +kubebuilder:validation:Minimum=1
	// +optional
	TimeoutSeconds *int64 `json:"timeoutSeconds,omitempty"`

	// TaskRef is the Task to run.
	// +required
	TaskRef SimpleReference `json:"taskRef"`
}

// PatternValue can hold a string, number, or boolean for exact matching.
// PatternValue represents a Quamina pattern value.
// It can be a plain value (string, number, boolean) for exact match,
// or an object with pattern operators like prefix, suffix, wildcard, etc.
// Examples:
//   - "value" (exact match string)
//   - 123 (exact match number)
//   - true (exact match boolean)
//
// +kubebuilder:pruning:PreserveUnknownFields
// +kubebuilder:validation:XPreserveUnknownFields
type PatternValue apiextensionsv1.JSON

// MarshalJSON returns the JSON that v holds.
func (v PatternValue) MarshalJSON() ([]byte, error) {
	return apiextensionsv1.JSON(v).MarshalJSON()
}

// UnmarshalJSON sets v to hold data.
func (v *PatternValue) UnmarshalJSON(data []byte) error {
	return (*apiextensionsv1.JSON)(v).UnmarshalJSON(data)
}

// FieldPattern represents all possible pattern values for a single field.
// Multiple values in the array are combined with OR logic (any value can match).
type FieldPattern []PatternValue
