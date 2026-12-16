package tinkerbell

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// +kubebuilder:subresource:status
// +kubebuilder:object:root=true
// +kubebuilder:metadata:labels=clusterctl.cluster.x-k8s.io=
// +kubebuilder:metadata:labels=clusterctl.cluster.x-k8s.io/move=
// +kubebuilder:resource:path=tasks,scope=Namespaced,categories=tinkerbell,shortName=t,singular=task
// +kubebuilder:storageversion

// Task is the Schema for the Task API.
// A Task is a reusable definition of Actions that can be referenced by Workflows for execution on Hardware.
type Task struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec TaskSpec `json:"spec,omitempty"`
}

// +kubebuilder:object:root=true

// TaskList contains a list of Tasks.
type TaskList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`

	Items []Task `json:"items"`
}

// TaskSpec defines the desired state of a Task.
type TaskSpec struct {
	// Actions are the list of individual Actions that are part of this Task.
	// +listType=map
	// +listMapKey=name
	Actions []Action `json:"actions"`

	// Env variables here are added to all Actions in the Task.
	// +optional
	Env map[string]string `json:"env,omitempty"`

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

	// Vars are custom variables that can be filled with arbitrary key-value pairs.
	// +optional
	Vars map[string]string `json:"vars,omitempty"`

	// Volumes defined here are added to all Actions in the Task.
	// +optional
	Volumes []Volume `json:"volumes,omitempty"`
}

// Action represents a Task Action.
type Action struct {
	// Name is a human readable name for the Action. It must be unique among the Task's Actions.
	// +kubebuilder:validation:MinLength=1
	// +required
	Name string `json:"name" yaml:"name"`

	// If determines whether the Action is executed. It is a string boolean:
	// the rendered value must be "true", "false", or "" (empty). Empty or
	// unset is treated as true. Rendered values other than "true", "false",
	// or "" are treated as false. The "true" and "false" values are case-insensitive,
	// so "True", "TRUE", "False", "FALSE" are all valid.
	//
	// The value is typically a Go template that evaluates to the boolean, e.g.
	// "{{ eq .hardware.spec.platform.arch \"x86_64\" }}". Templating runs before
	// the result is parsed, so the template output — not the raw field — is what
	// must resolve to true/false/"".
	// +optional
	If string `json:"if,omitempty,omitzero" yaml:"if,omitempty,omitzero"`

	// Image is an OCI image. Should generally be a fully qualified OCI image reference.
	// For example, quay.io/tinkerbell/actions/image2disk:v1.0.0 or docker.io/library/alpine:3.23
	Image string `json:"image" yaml:"image"`

	// Command defines the command to use when launching the image. It overrides the default command
	// (entrypoint) of the Action image. It is the path to an executable program, or a program name
	// resolved through the image's PATH, as Docker does. When omitted, the image's default
	// command/entrypoint is used.
	// +kubebuilder:validation:Pattern=`^\S+$`
	// +optional
	Command string `json:"command,omitempty,omitzero" yaml:"command,omitempty,omitzero"`

	// Args are a set of arguments to be passed to the command executed by the container on launch.
	// +optional
	Args []string `json:"args,omitempty,omitzero" yaml:"args,omitempty,omitzero"`

	// Env defines environment variables that will be available inside a container.
	// +optional
	Env map[string]string `json:"env,omitempty,omitzero" yaml:"env,omitempty,omitzero"`

	// Volumes defines the volumes that will be mounted into the container.
	// +optional
	Volumes []Volume `json:"volumes,omitempty,omitzero" yaml:"volumes,omitempty,omitzero"`

	// Namespaces defines the Linux namespaces with which the container should configured.
	// +optional
	Namespaces Namespaces `json:"namespaces,omitempty,omitzero" yaml:"namespaces,omitempty,omitzero"`

	// Retries is the number of times the Action should be run until completed successfully.
	// Zero value means no retries.
	// +kubebuilder:validation:Minimum=0
	Retries *int32 `json:"retries,omitempty,omitzero" yaml:"retries,omitempty,omitzero"`

	// TimeoutSeconds is how long the Action may run before it fails, including all retries.
	// Unset means no limit.
	// +kubebuilder:validation:Minimum=1
	// +optional
	TimeoutSeconds *int64 `json:"timeoutSeconds,omitempty,omitzero" yaml:"timeoutSeconds,omitempty,omitzero"`

	// Background or Detach indicates that the Action should be run in the background and not block the execution of other Actions.
	// The Action will report back as successful before the Action is executed in the background.
	// Then the Action will be run in the background and move on to the next Action immediately without waiting for completion.
	// This is useful for Actions that do things like kexec, reboot, or power off a machine.
	// +optional
	Background *bool `json:"background,omitempty,omitzero" yaml:"background,omitempty,omitzero"`

	// PrivilegedModeDisabled indicates whether the Action should run in privileged mode or not.
	// default is false, meaning privileged mode is enabled by default.
	// +optional
	PrivilegedModeDisabled *bool `json:"privilegedModeDisabled,omitempty,omitzero" yaml:"privilegedModeDisabled,omitempty,omitzero"`
}

// Volume is a specification for mounting a location on a Host into an Action container.
// Volumes take the form {SRC-VOLUME-NAME | SRC-HOST-DIR}:TGT-CONTAINER-DIR:OPTIONS.
// When specifying a VOLUME-NAME that does not exist it will be created for you.
// Examples:
//
// Read-only bind mount bound to /data
//
//	/etc/data:/data:ro
//
// Writable volume name bound to /data
//
//	shared_volume:/data
//
// See https://docs.docker.com/storage/volumes/ for additional details.
type Volume string

// Namespaces defines the Linux namespaces to use for the container.
// See https://man7.org/linux/man-pages/man7/namespaces.7.html.
type Namespaces struct {
	// Network defines the network namespace.
	// +optional
	Network string `json:"network,omitempty,omitzero" yaml:"network,omitempty,omitzero"`

	// PID defines the PID namespace
	// +optional
	PID string `json:"pid,omitempty,omitzero" yaml:"pid,omitempty,omitzero"`

	// Mount defines the mount namespace.
	// +optional
	Mount string `json:"mount,omitempty,omitzero" yaml:"mount,omitempty,omitzero"`

	// IPC defines the IPC namespace.
	// +optional
	IPC string `json:"ipc,omitempty,omitzero" yaml:"ipc,omitempty,omitzero"`
}
