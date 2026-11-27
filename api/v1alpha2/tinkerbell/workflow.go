package tinkerbell

import (
	"github.com/tinkerbell/tinkerbell/api/v1alpha2/tinkerbell/bmc"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// +kubebuilder:subresource:status
// +kubebuilder:object:root=true
// +kubebuilder:resource:path=workflows,scope=Namespaced,categories=tinkerbell,shortName=wf,singular=workflow
// +kubebuilder:storageversion
// +kubebuilder:printcolumn:JSONPath=".status.metadata.workflow.state",name="Workflow State",type=string
// +kubebuilder:printcolumn:JSONPath=".status.metadata.task.name",name="Task Name",type=string
// +kubebuilder:printcolumn:JSONPath=".status.metadata.action.name",name="Action Name",type=string
// +kubebuilder:printcolumn:JSONPath=".metadata.creationTimestamp",name="Age",type="date"
// +kubebuilder:printcolumn:JSONPath=".status.metadata.task.state",name="Task State",type=string,priority=1
// +kubebuilder:printcolumn:JSONPath=".status.metadata.task.agentID",name="Task Agent",type=string,priority=1
// +kubebuilder:printcolumn:JSONPath=".status.metadata.task.hardware",name="Task Hardware",type=string,priority=1
// +kubebuilder:printcolumn:JSONPath=".status.conditions[?(@.type=='TemplateRenderedSuccess')].status",name="Task Rendering",type=string,priority=1
// +kubebuilder:printcolumn:JSONPath=".metadata.annotations['tinkerbell.org/disabled']",name="Disabled",type=string,priority=1

// Workflow is the Schema for the Workflow API.
// A Workflow orchestrates one or more Tasks with boot options, hardware references, and templating for provisioning Hardware.
type Workflow struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   WorkflowSpec   `json:"spec,omitempty"`
	Status WorkflowStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true

// WorkflowList contains a list of Workflows.
type WorkflowList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`

	Items []Workflow `json:"items"`
}

// WorkflowSpec defines Tasks and associated options.
// +kubebuilder:validation:XValidation:rule="!has(self.tasks) || self.tasks.all(t, !has(t.agentID) || (has(self.agents) && self.agents.exists(a, a.id == t.agentID)))",message="tasks[].agentID must name an Agent in spec.agents"
type WorkflowSpec struct {
	// Agents are Agents that exist only for this Workflow, for Agents without a Hardware object.
	// A Task runs on one of them by naming it in tasks[].agentID.
	// +optional
	// +listType=map
	// +listMapKey=id
	// +kubebuilder:validation:MaxItems=32
	Agents []WorkflowAgent `json:"agents,omitempty"`

	// Disabled pauses the Workflow when set to true, preventing its Tasks from
	// executing. When false or unset, the Workflow runs normally.
	// +optional
	Disabled *bool `json:"disabled,omitempty"`

	// Globals are extra configuration that is applied to all Tasks in the Workflow.
	Globals *Extra `json:"globals,omitempty"`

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

	// TimeoutSeconds is how long the Workflow may run before it fails. The time starts when the
	// Workflow first acts, by running a Workflow Task's boot operations or by an Agent picking up a
	// Task, and includes all boot operations and retries. Unset means no limit.
	// +kubebuilder:validation:Minimum=1
	// +optional
	TimeoutSeconds *int64 `json:"timeoutSeconds,omitempty"`

	// Tasks that are run as part of the Workflow.
	// +listType=map
	// +listMapKey=name
	// +kubebuilder:validation:MaxItems=32
	Tasks []WorkflowTask `json:"tasks,omitempty"`

	// Vars are custom variables that can be filled with arbitrary key-value pairs.
	// +optional
	Vars map[string]string `json:"vars,omitempty"`
}

type Extra struct {
	// Env variables defined here are additive to any existing environment variables.
	// +optional
	Env map[string]string `json:"env,omitempty"`

	// TemplateMap is a mapping of key/values that will be used when templating a Task.
	// +optional
	TemplateMap map[string]string `json:"templateMap,omitempty"`

	// Volumes defined here are additive to any existing volumes.
	// +optional
	Volumes []Volume `json:"volumes,omitempty"`
}

// WorkflowAgent is an Agent that exists only for a Workflow. Its identity comes from the Workflow
// rather than a Hardware object.
type WorkflowAgent struct {
	// ID is the Agent's ID.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	// +required
	ID string `json:"id"`

	// Authentication is how the Agent proves its identity.
	// +required
	Authentication WorkflowAgentAuthentication `json:"authentication"`
}

// WorkflowAgentAuthentication is how a Workflow-scoped Agent proves its identity.
type WorkflowAgentAuthentication struct {
	// Wireguard authenticates the Agent by its WireGuard key.
	// +required
	Wireguard WorkflowAgentWireguard `json:"wireguard"`
}

// WorkflowAgentWireguard is a Workflow-scoped Agent's WireGuard key.
type WorkflowAgentWireguard struct {
	// PublicKey is the Agent's WireGuard public key, base64 encoded.
	// +kubebuilder:validation:Pattern=`^[A-Za-z0-9+/]{42}[AEIMQUYcgkosw480]=$`
	// +required
	PublicKey string `json:"publicKey"`
}

// RenderPolicy picks when a Workflow Task is rendered.
// +kubebuilder:validation:Enum=OnCreate;OnCheckIn
type RenderPolicy string

const (
	// RenderPolicyOnCreate renders the Task when the Workflow is created.
	RenderPolicyOnCreate RenderPolicy = "OnCreate"

	// RenderPolicyOnCheckIn renders the Task when its Agent checks in.
	RenderPolicyOnCheckIn RenderPolicy = "OnCheckIn"
)

// WorkflowTask defines a Workflow Task, an item of a Workflow's tasks that runs a Task on an Agent or Hardware.
// +kubebuilder:validation:XValidation:rule="has(self.agentID) != has(self.hardwareRef)",message="exactly one of agentID or hardwareRef must be specified"
// +kubebuilder:validation:XValidation:rule="!has(self.bootOptions) || has(self.hardwareRef)",message="bootOptions requires hardwareRef"
type WorkflowTask struct {
	// Name identifies the Workflow Task within the Workflow. It must be unique among the Workflow's Tasks.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=63
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`
	// +required
	Name string `json:"name"`

	// AgentID is the ID of the Workflow-scoped Agent, from spec.agents, that runs this Task.
	// Mutually exclusive with HardwareRef.
	// +kubebuilder:validation:MaxLength=253
	// +optional
	AgentID string `json:"agentID,omitempty"`

	// RenderPolicy picks when the Task is rendered. OnCheckIn renders the Task, along with the
	// Hardware and Workflow it reads, when the Task's Agent checks in.
	// +kubebuilder:default=OnCreate
	// +optional
	RenderPolicy RenderPolicy `json:"renderPolicy,omitempty"`

	// Extra configuration that is applied to this specific Task.
	// +optional
	Extra *Extra `json:"extra,omitempty"`

	// HardwareRef is the Hardware this Task is for. The Task runs on the Hardware's Agent,
	// templates read the Hardware as .hardware, and BootOptions boot it.
	// Mutually exclusive with AgentID.
	// +optional
	HardwareRef *SimpleReference `json:"hardwareRef,omitempty"`

	// BootOptions are options that control the booting of the Hardware in HardwareRef.
	// +optional
	BootOptions *BootOptions `json:"bootOptions,omitempty,omitzero"`

	// TimeoutSeconds is how long this Workflow Task may run before it fails. The time starts when its
	// boot operations start, or when an Agent picks up its Task if it has none, and includes
	// retries and the boot operations that run after the Task. Unset means no limit.
	// +kubebuilder:validation:Minimum=1
	// +optional
	TimeoutSeconds *int64 `json:"timeoutSeconds,omitempty"`

	// TaskRef is the Task associated with this Workflow.
	// Omit it for a Task that only runs boot operations.
	// +optional
	TaskRef *SimpleReference `json:"taskRef,omitempty"`
}

// BootOptions are options that control the booting of Hardware.
type BootOptions struct {
	// ToggleNetboot indicates whether the the field in the associated Hardware for allowing network booting should
	// be enabled before the Task is executed and disabled after the Task has completed successfully.
	// HardwareRef must be set.
	// +optional
	ToggleNetboot bool `json:"toggleNetboot,omitempty"`

	// ISOURL is the URL of the ISO that will be one-time booted.
	// When this field is set, a job.bmc.tinkerbell.org object will be created
	// for getting the associated Hardware into a CDROM booting state.
	// HardwareRef must name a Hardware that has a bmc.
	// BootMode must be set to "isoboot".
	// +optional
	// +kubebuilder:validation:Format=uri
	ISOURL string `json:"isoURL,omitempty"`

	// BootMode is the type of booting that will be done. One of "netboot", "isoboot", or "customboot".
	// +optional
	// +kubebuilder:validation:Enum=netboot;isoboot;customboot
	BootMode BootMethod `json:"bootMode,omitempty"`

	// Customboot is the configuration for the "customboot" boot mode.
	// This allows users to define custom BMC Operations for pre and post a Task.
	// +optional
	Customboot *Customboot `json:"customboot,omitempty,omitzero"`
}

// Customboot defines the configuration for the customboot boot mode.
type Customboot struct {
	// PreOperations are the BMC operations that will be run before any Task Actions.
	// In most cases these operations should get a machine into a state where a Tink Agent is running.
	// +kubebuilder:validation:MaxItems=32
	PreOperations []bmc.Operations `json:"preOperations,omitempty"`
	// PostOperations are the BMC operations that will be run after all Task Actions have completed.
	// In most cases these operations should get a machine into a state where it can be powered off or rebooted and remove any mounted virtual media.
	// These operations will be run only if all the associated Task Actions complete successfully.
	// +kubebuilder:validation:MaxItems=32
	PostOperations []bmc.Operations `json:"postOperations,omitempty"`
}

func (b BootOptions) IsZero() bool {
	return b.ISOURL == "" && !b.ToggleNetboot && b.BootMode == "" && (b.Customboot == nil || b.Customboot.IsZero())
}

func (c Customboot) IsZero() bool {
	return len(c.PreOperations) == 0 && len(c.PostOperations) == 0
}
