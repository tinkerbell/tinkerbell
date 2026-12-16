package tinkerbell

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
)

// WorkflowStatus defines the observed state of a Workflow.
type WorkflowStatus struct {
	// StartTime is when the Workflow first acted, by running a Workflow Task's boot operations or by
	// an Agent picking up a Task. The Workflow's timeout counts from it.
	// +optional
	StartTime *metav1.Time `json:"startTime,omitempty"`

	// Conditions are the latest observations of the Workflow's state. The Succeeded condition
	// summarizes it: Unknown while the Workflow is active, then True or False.
	// +optional
	// +listType=map
	// +listMapKey=type
	// +patchStrategy=merge
	// +patchMergeKey=type
	Conditions []metav1.Condition `json:"conditions,omitempty" patchStrategy:"merge" patchMergeKey:"type"`

	// Tasks are the observed states of the Workflow's Workflow Tasks.
	// +optional
	// +listType=map
	// +listMapKey=name
	// +kubebuilder:validation:MaxItems=32
	Tasks []WorkflowTaskStatus `json:"tasks,omitempty"`
}

// WorkflowTaskStatus is the observed state of a Workflow Task.
type WorkflowTaskStatus struct {
	// Name is the name of the Workflow Task in spec.tasks.
	// +required
	Name string `json:"name"`

	// ID uniquely identifies the Workflow Task across all Workflows.
	// +optional
	ID types.UID `json:"id,omitempty"`

	// State is where the Workflow Task is in its run.
	// +optional
	State WorkflowTaskState `json:"state,omitempty"`

	// Reason is a CamelCase word for why the Workflow Task is in its State, such as TimedOut.
	// +optional
	Reason string `json:"reason,omitempty"`

	// Message is a human readable explanation of the Workflow Task's State.
	// +optional
	Message string `json:"message,omitempty"`

	// AgentID is the ID of the Agent that runs the Workflow Task's Task.
	// +optional
	AgentID string `json:"agentID,omitempty"`

	// StartTime is when the Workflow Task started. Its timeout counts from it.
	// +optional
	StartTime *metav1.Time `json:"startTime,omitempty"`

	// EndTime is when the Workflow Task finished.
	// +optional
	EndTime *metav1.Time `json:"endTime,omitempty"`

	// Boot is the observed state of the Workflow Task's boot operations.
	// +optional
	Boot *BootStatus `json:"boot,omitempty"`

	// Actions are the Actions of the Task after rendering, with the env and volumes of the Task,
	// the Workflow and the Workflow Task merged in, and their observed states.
	// +optional
	// +listType=map
	// +listMapKey=name
	Actions []ActionStatus `json:"actions,omitempty"`
}

// ActionStatus is a rendered Action and its observed state.
type ActionStatus struct {
	Action `json:",inline"`

	// ID uniquely identifies the Action across all Workflows.
	// +optional
	ID types.UID `json:"id,omitempty"`

	// State is where the Action is in its run.
	// +optional
	State ActionState `json:"state,omitempty"`

	// Reason is a CamelCase word for why the Action is in its State, such as TimedOut.
	// +optional
	Reason string `json:"reason,omitempty"`

	// Message is a human readable explanation of the Action's State.
	// +optional
	Message string `json:"message,omitempty"`

	// StartTime is when the Action started. Its timeout counts from it.
	// +optional
	StartTime *metav1.Time `json:"startTime,omitempty"`

	// EndTime is when the Action finished.
	// +optional
	EndTime *metav1.Time `json:"endTime,omitempty"`
}

// BootStatus is the observed state of a Workflow Task's boot operations.
type BootStatus struct {
	// NetbootEnabledTime is when the Workflow enabled netboot on the Hardware, under the
	// EnabledDuringTask netboot policy.
	// +optional
	NetbootEnabledTime *metav1.Time `json:"netbootEnabledTime,omitempty"`

	// NetbootDisabledTime is when the Workflow disabled netboot on the Hardware again, after the
	// Task succeeded.
	// +optional
	NetbootDisabledTime *metav1.Time `json:"netbootDisabledTime,omitempty"`

	// Jobs are the job.bmc.tinkerbell.org objects the Workflow created to boot the Hardware, by name.
	// +optional
	Jobs map[string]JobStatus `json:"jobs,omitempty"`
}

// JobStatus holds the state of a specific job.bmc.tinkerbell.org object created.
type JobStatus struct {
	// UID is the UID of the job.bmc.tinkerbell.org object associated with this workflow.
	// This is used to uniquely identify the job.bmc.tinkerbell.org object, as
	// all objects for a specific Hardware/Machine.bmc.tinkerbell.org are created with the same name.
	UID types.UID `json:"uid,omitempty"`

	// Complete indicates whether the created job.bmc.tinkerbell.org has reported its conditions as complete.
	Complete bool `json:"complete,omitempty"`

	// ExistingJobDeleted indicates whether any existing job.bmc.tinkerbell.org was deleted.
	// The name of each job.bmc.tinkerbell.org object created by the controller is the same, so only one can exist at a time.
	// Using the same name was chosen so that there is only ever 1 job.bmc.tinkerbell.org per Hardware/Machine.bmc.tinkerbell.org.
	// This makes clean up easier and we dont just orphan jobs every time.
	ExistingJobDeleted bool `json:"existingJobDeleted,omitempty"`
}

// WorkflowTaskState is where a Workflow Task is in its run.
// +kubebuilder:validation:Enum=Pending;Preparing;WaitingForAgent;Running;Finishing;Succeeded;Failed
type WorkflowTaskState string

const (
	// WorkflowTaskStatePending means the Workflow Task hasn't started; it waits for the Workflow Tasks before it.
	WorkflowTaskStatePending WorkflowTaskState = "Pending"

	// WorkflowTaskStatePreparing means the boot operations that run before the Task are running.
	WorkflowTaskStatePreparing WorkflowTaskState = "Preparing"

	// WorkflowTaskStateWaitingForAgent means the Hardware is booted and no Agent has picked up the
	// Task yet.
	WorkflowTaskStateWaitingForAgent WorkflowTaskState = "WaitingForAgent"

	// WorkflowTaskStateRunning means an Agent is running the Task's Actions.
	WorkflowTaskStateRunning WorkflowTaskState = "Running"

	// WorkflowTaskStateFinishing means the boot operations that run after the Task are running.
	WorkflowTaskStateFinishing WorkflowTaskState = "Finishing"

	// WorkflowTaskStateSucceeded means the Workflow Task finished successfully.
	WorkflowTaskStateSucceeded WorkflowTaskState = "Succeeded"

	// WorkflowTaskStateFailed means the Workflow Task failed. Its Reason says why.
	WorkflowTaskStateFailed WorkflowTaskState = "Failed"
)

// ActionState is where an Action is in its run.
// +kubebuilder:validation:Enum=Pending;Running;Succeeded;Failed
type ActionState string

const (
	// ActionStatePending means the Action hasn't started.
	ActionStatePending ActionState = "Pending"

	// ActionStateRunning means an Agent is running the Action.
	ActionStateRunning ActionState = "Running"

	// ActionStateSucceeded means the Action finished successfully.
	ActionStateSucceeded ActionState = "Succeeded"

	// ActionStateFailed means the Action failed. Its Reason says why.
	ActionStateFailed ActionState = "Failed"
)

// Condition types of a Workflow.
const (
	// WorkflowConditionSucceeded summarizes the Workflow: Unknown while it is active, True when
	// all of its Workflow Tasks succeeded, and False when one failed.
	WorkflowConditionSucceeded = "Succeeded"

	// WorkflowConditionDisabled is True while the tinkerbell.org/disabled annotation keeps the
	// Workflow from starting.
	WorkflowConditionDisabled = "Disabled"

	// TemplateRenderedSuccess is False, with the error as its message, while a Workflow Task
	// cannot render: a Task, Hardware or reference it needs is missing or its template fails. The
	// Task stays Pending and rendering is retried; the failure becomes final only when the Workflow
	// times out. v1alpha1 clients read it as the condition of the same name.
	TemplateRenderedSuccess = "TemplateRenderedSuccess"
)

// Reasons of a Workflow's conditions, and of a Workflow Task's or an Action's State.
const (
	// ReasonPending means the Workflow hasn't started.
	ReasonPending = "Pending"

	// ReasonRunning means the Workflow is running.
	ReasonRunning = "Running"

	// ReasonSucceeded means the Workflow finished successfully.
	ReasonSucceeded = "Succeeded"

	// ReasonDisabled means the tinkerbell.org/disabled annotation keeps the Workflow from starting.
	ReasonDisabled = "Disabled"

	// ReasonTimedOut means the Workflow, Workflow Task or Action ran longer than its timeoutSeconds.
	ReasonTimedOut = "TimedOut"

	// ReasonBootFailed means a Workflow Task's boot operations failed.
	ReasonBootFailed = "BootFailed"

	// ReasonRenderFailed means a Workflow Task's Task, or the Hardware or Workflow it reads, failed
	// to render.
	ReasonRenderFailed = "RenderFailed"

	// ReasonActionFailed means an Action failed.
	ReasonActionFailed = "ActionFailed"
)
