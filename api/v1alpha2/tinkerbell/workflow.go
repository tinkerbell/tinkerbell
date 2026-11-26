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

	// TaskInputs here apply to every Task in the Workflow.
	TaskInputs `json:",inline"`
}

// TaskInputs are values a Workflow passes to the Tasks it runs. An env key set on a Workflow Task
// overrides the same key set on the Workflow, which overrides the same key set in the Task.
type TaskInputs struct {
	// Env are environment variables for the Task's Actions.
	// +optional
	Env map[string]string `json:"env,omitempty"`

	// Vars are values the Task can read in templates through .workflow, such as
	// {{ .workflow.spec.vars.key }}.
	// +optional
	Vars map[string]string `json:"vars,omitempty"`

	// Volumes are added to the volumes of the Task's Actions.
	// +optional
	// +listType=atomic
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
// +kubebuilder:validation:XValidation:rule="!has(self.boot) || has(self.hardwareRef)",message="boot requires hardwareRef"
// +kubebuilder:validation:XValidation:rule="has(self.taskRef) || has(self.boot)",message="at least one of taskRef or boot must be specified"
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

	// TaskInputs here apply only to this Workflow Task.
	TaskInputs `json:",inline"`

	// HardwareRef is the Hardware this Task is for. The Task runs on the Hardware's Agent,
	// templates read the Hardware as .hardware, and Boot boots it.
	// Mutually exclusive with AgentID.
	// +optional
	HardwareRef *SimpleReference `json:"hardwareRef,omitempty"`

	// Boot controls how the Hardware in HardwareRef is booted for this Workflow Task.
	// +optional
	Boot *Boot `json:"boot,omitempty,omitzero"`

	// TimeoutSeconds is how long this Workflow Task may run before it fails. The time starts when its
	// boot operations start, or when an Agent picks up its Task if it has none, and includes
	// retries and the boot operations that run after the Task. Unset means no limit.
	// +kubebuilder:validation:Minimum=1
	// +optional
	TimeoutSeconds *int64 `json:"timeoutSeconds,omitempty"`

	// TaskRef is the Task associated with this Workflow.
	// Omit it for a Workflow Task that only boots the Hardware.
	// +optional
	TaskRef *SimpleReference `json:"taskRef,omitempty"`
}

// Boot controls how a Workflow boots the Hardware of a Workflow Task.
// +kubebuilder:validation:MinProperties=1
// +kubebuilder:validation:XValidation:rule="has(self.iso) == (has(self.method) && self.method == 'ISO')",message="iso must be set when, and only when, method is ISO"
// +kubebuilder:validation:XValidation:rule="has(self.custom) == (has(self.method) && self.method == 'Custom')",message="custom must be set when, and only when, method is Custom"
type Boot struct {
	// Method is how the Hardware is booted, through its BMC, before the Task runs.
	// Unset means the Workflow doesn't boot the Hardware.
	// +optional
	Method BootMethod `json:"method,omitempty"`

	// NetbootPolicy is what the Workflow does with the Hardware's netboot setting.
	// Unset means Unchanged.
	// +optional
	NetbootPolicy NetbootPolicy `json:"netbootPolicy,omitempty"`

	// ISO configures the ISO method.
	// +optional
	ISO *ISOBoot `json:"iso,omitempty"`

	// Custom configures the Custom method.
	// +optional
	Custom *CustomBoot `json:"custom,omitempty"`
}

// BootMethod is how a Workflow boots Hardware through its BMC.
// +kubebuilder:validation:Enum=Netboot;ISO;Custom
type BootMethod string

const (
	// BootMethodNetboot sets the Hardware's next boot device to PXE and power cycles it.
	BootMethodNetboot BootMethod = "Netboot"

	// BootMethodISO mounts the ISO in iso.url as virtual media, boots the Hardware from it, and
	// ejects it after the Task succeeds.
	BootMethodISO BootMethod = "ISO"

	// BootMethodCustom runs custom.preOperations before the Task and custom.postOperations after it.
	BootMethodCustom BootMethod = "Custom"
)

// NetbootPolicy is what a Workflow does with the netboot setting of the Hardware it boots.
// +kubebuilder:validation:Enum=Unchanged;EnabledDuringTask
type NetbootPolicy string

const (
	// NetbootPolicyUnchanged leaves the Hardware's netboot setting as it is.
	NetbootPolicyUnchanged NetbootPolicy = "Unchanged"

	// NetbootPolicyEnabledDuringTask enables netboot on the Hardware before the Task runs and
	// disables it after the Task succeeds.
	NetbootPolicyEnabledDuringTask NetbootPolicy = "EnabledDuringTask"
)

// ISOBoot configures the ISO boot method.
type ISOBoot struct {
	// URL is the URL of the ISO the Hardware boots from once.
	// +kubebuilder:validation:Format=uri
	// +required
	URL string `json:"url"`
}

// CustomBoot configures the Custom boot method.
type CustomBoot struct {
	// PreOperations are the BMC operations that run before the Task.
	// In most cases these operations should get a machine into a state where a Tink Agent is running.
	// +optional
	// +listType=atomic
	// +kubebuilder:validation:MaxItems=32
	PreOperations []bmc.Operations `json:"preOperations,omitempty"`

	// PostOperations are the BMC operations that run after the Task, only if it succeeds.
	// In most cases these operations should get a machine into a state where it can be powered off or rebooted and remove any mounted virtual media.
	// +optional
	// +listType=atomic
	// +kubebuilder:validation:MaxItems=32
	PostOperations []bmc.Operations `json:"postOperations,omitempty"`
}

// IsZero reports whether no field of b is set.
func (b Boot) IsZero() bool {
	return b.Method == "" && b.NetbootPolicy == "" && b.ISO == nil && b.Custom == nil
}
