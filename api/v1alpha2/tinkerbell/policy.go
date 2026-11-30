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
	// Rules defines the different types of rules that are applied for a Policy.
	Rules Rules `json:"rules,omitempty"`
}

// Rules defines the different types of rules that are applied for a Policy.
type Rules struct {
	// WorkflowAutoCreation defines rules for automatically creating Workflows based on Agent attributes.
	// Multiple rules in this array are combined with OR logic (any rule can match).
	// Within each rule, fields are combined with AND logic (all specified fields must match).
	// If any rule matches, the corresponding Workflow will be created.
	// +optional
	WorkflowAutoCreation []WorkflowRule `json:"workflowAutoCreation,omitempty"`

	// ReferenceAccess defines rules for granting access to References based on object pattern matching.
	ReferenceAccess *ReferenceRules `json:"referenceAccess,omitempty"`
}

type ReferenceRules struct {
	// Hardware defines rules for granting Hardware objects access to References.
	// Multiple rules in this array are combined with OR logic (any rule can match).
	// Within each rule, fields are combined with AND logic (all specified fields must match).
	// If any rule matches, the Hardware templating will have access to the Reference object(s) through the corresponding Hardware object.
	// +optional
	Hardware *RuleLists `json:"hardware,omitempty"`

	// Task defines rules for granting Task objects access to References.
	// Multiple rules in this array are combined with OR logic (any rule can match).
	// Within each rule, fields are combined with AND logic (all specified fields must match).
	// If any rule matches, the Task templating will have access to the Reference object(s) through the corresponding Task object.
	// +optional
	Task *RuleLists `json:"task,omitempty"`

	// Workflow defines rules for granting Workflow objects access to References.
	// Multiple rules in this array are combined with OR logic (any rule can match).
	// Within each rule, fields are combined with AND logic (all specified fields must match).
	// If any rule matches, the Workflow templating will have access to the Reference object(s) through the corresponding Workflow object.
	// +optional
	Workflow *RuleLists `json:"workflow,omitempty"`
}

type RuleLists struct {
	// AllowRules represents a set of AccessRules that are explicitly allowed.
	// +optional
	Allow AllowRules `json:"allow,omitempty"`
	// DenyRules represents a set of AccessRules that are explicitly denied.
	// +optional
	Deny DenyRules `json:"deny,omitempty"`
}

// AllowRules represents a set of AccessRules that are explicitly allowed.
type AllowRules []AccessRule

// DenyRules represents a set of AccessRules that are explicitly denied.
type DenyRules []AccessRule

// WorkflowRule defines the Rules, options, and Workflow to be created on rules match.
type WorkflowRule struct {
	// Rules is a list of Quamina patterns used to match against the attributes of an Agent.
	// See https://github.com/timbray/quamina/blob/main/PATTERNS.md for more information on the required format.
	// Field names follow Attributes, but a list in Attributes is written as an object,
	// because a pattern field matches when any element of the list matches. For example,
	// {"networkInterfaces": {"ports": {"mac": [{"wildcard": "*"}]}}} matches any Agent with a MAC address.
	// Field names aren't validated; a misspelled field never matches.
	// Multiple rules in this array are combined with OR logic (any rule can match).
	// Within each rule, fields are combined with AND logic (all specified fields must match).
	// If any rule matches, the corresponding Workflow will be created.
	// +optional
	// +listType=atomic
	Rules []AttributesPattern `json:"rules,omitempty"`

	// Config holds the configuration used to create the Workflow when a rule matches.
	Config WorkflowConfig `json:"config,omitempty"`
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

// AccessRule represents a Quamina pattern for matching reference access events.
// Multiple fields within a single rule are combined with AND logic.
// Use an array of AccessRule to combine multiple rules with OR logic.
//
// +kubebuilder:validation:XValidation:rule="has(self.source) || has(self.reference)",message="at least one of source or reference must be specified"
type AccessRule struct {
	// Source matches the object making the reference.
	// +optional
	Source *SourcePattern `json:"source,omitempty"`

	// Reference matches the object being referenced.
	// +optional
	Reference *ReferencePattern `json:"reference,omitempty"`
}

// SourcePattern matches attributes of the source Hardware object.
//
// +kubebuilder:validation:MinProperties=1
type SourcePattern struct {
	// Name matches the name of the object.
	// Multiple values are combined with OR logic.
	// +optional
	Name FieldPattern `json:"name,omitempty"`

	// Labels matches labels of the object.
	// Multiple values are combined with OR logic.
	// +optional
	Labels FieldPattern `json:"labels,omitempty"`
}

// ReferencePattern matches attributes of the referenced Kubernetes object.
//
// +kubebuilder:validation:MinProperties=1
type ReferencePattern struct {
	// Name matches the name of the referenced object.
	// Multiple values are combined with OR logic.
	// +optional
	Name FieldPattern `json:"name,omitempty"`

	// Group matches the API group of the referenced object.
	// Multiple values are combined with OR logic.
	// +optional
	Group FieldPattern `json:"group,omitempty"`

	// Version matches the API version of the referenced object.
	// Multiple values are combined with OR logic.
	// +optional
	Version FieldPattern `json:"version,omitempty"`

	// Resource matches the resource type (plural) of the referenced object.
	// Multiple values are combined with OR logic.
	// +optional
	Resource FieldPattern `json:"resource,omitempty"`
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
