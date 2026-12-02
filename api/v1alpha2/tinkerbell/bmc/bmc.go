/*
Copyright 2025 Tinkerbell.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

// Package bmc contains API GroupVersion definition for the BMC v1alpha2 API.
// +kubebuilder:object:generate=true
// +groupName=bmc.tinkerbell.org
// +versionName:=v1alpha2
package bmc

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	runtime "k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

var (
	GroupVersion = schema.GroupVersion{Group: "bmc.tinkerbell.org", Version: "v1alpha2"}

	// schemeBuilder is used to add go types to the GroupVersionKind scheme.
	schemeBuilder = runtime.NewSchemeBuilder(addKnownTypes)

	// AddToScheme adds the types in this group-version to the given scheme.
	AddToScheme = schemeBuilder.AddToScheme
)

// addKnownTypes adds the set of types defined in this package to the supplied scheme.
// This returns nil in order to comply with the expected function signature in runtime.NewSchemeBuilder.
func addKnownTypes(scheme *runtime.Scheme) error {
	scheme.AddKnownTypes(GroupVersion, &Job{}, &JobList{})
	metav1.AddToGroupVersion(scheme, GroupVersion)
	return nil
}

// Connection contains connection data for a Baseboard Management Controller.
type Connection struct {
	// CredentialsSecretRef references the Secret that holds the username and password for
	// authenticating to the BMC.
	// This is optional as it is not required when using the RPC provider.
	// +optional
	CredentialsSecretRef *CredentialsSecretReference `json:"credentialsSecretRef,omitempty"`

	// Host is the IP address or hostname of the BMC.
	// +kubebuilder:validation:MinLength=1
	// +required
	Host string `json:"host"`

	// ProviderOptions contains provider specific options. Options for a provider configure it only;
	// ProviderSelection decides whether it is tried.
	// +optional
	ProviderOptions *ProviderOptions `json:"providerOptions,omitempty"`

	// ProviderSelection is which bmclib providers are tried, and in what order.
	// Unset means every provider, in bmclib's default order.
	// +optional
	ProviderSelection *ProviderSelection `json:"providerSelection,omitempty"`

	// TLS is how the BMC's TLS certificate is verified.
	// Unset means it is verified against the system's trusted CAs.
	// +optional
	TLS *TLS `json:"tls,omitempty"`
}

// CredentialsSecretReference references a Secret, in the namespace of the object that holds the
// reference, that holds a username and password. The default keys match those of a
// kubernetes.io/basic-auth Secret.
// +kubebuilder:validation:XValidation:rule="(has(self.usernameKey) ? self.usernameKey : 'username') != (has(self.passwordKey) ? self.passwordKey : 'password')",message="usernameKey and passwordKey must differ"
type CredentialsSecretReference struct {
	// Name of the Secret.
	// +kubebuilder:validation:MinLength=1
	// +required
	Name string `json:"name"`

	// UsernameKey is the key within the Secret's data that holds the username.
	// Unset means "username".
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	// +optional
	UsernameKey string `json:"usernameKey,omitempty"`

	// PasswordKey is the key within the Secret's data that holds the password.
	// Unset means "password".
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	// +optional
	PasswordKey string `json:"passwordKey,omitempty"`
}

// TLS is how a connection verifies a BMC's TLS certificate.
// +kubebuilder:validation:XValidation:rule="!(has(self.caBundleConfigMapRef) && self.?verificationDisabled.orValue(false))",message="caBundleConfigMapRef can't be set when verificationDisabled is true"
type TLS struct {
	// CABundleConfigMapRef references the key of a ConfigMap, in the namespace of the object that
	// holds the connection, that holds the PEM-encoded CA certificates to verify the BMC's
	// certificate against, instead of the system's trusted CAs. A CA certificate isn't secret, so
	// it lives in a ConfigMap rather than a Secret.
	// +optional
	CABundleConfigMapRef *ConfigMapKeyReference `json:"caBundleConfigMapRef,omitempty"`

	// VerificationDisabled, when true, skips verifying the BMC's certificate.
	// Unset is equivalent to false.
	// +optional
	VerificationDisabled *bool `json:"verificationDisabled,omitempty"`
}

// ProviderSelection is which bmclib providers a connection tries, and in what order.
type ProviderSelection struct {
	// Policy is how Providers are used.
	// +required
	Policy ProviderSelectionPolicy `json:"policy"`

	// Providers are the providers to try, in order.
	// +required
	// +listType=atomic
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=12
	// +kubebuilder:validation:XValidation:rule="self.all(p, self.exists_one(q, q == p))",message="providers must not repeat"
	Providers []ProviderName `json:"providers"`
}

// ProviderSelectionPolicy is how a ProviderSelection's Providers are used.
// +kubebuilder:validation:Enum=Prefer;Only
type ProviderSelectionPolicy string

const (
	// ProviderSelectionPolicyPrefer tries Providers first, in order, then every other provider in
	// bmclib's default order.
	ProviderSelectionPolicyPrefer ProviderSelectionPolicy = "Prefer"

	// ProviderSelectionPolicyOnly tries only Providers, in order.
	ProviderSelectionPolicyOnly ProviderSelectionPolicy = "Only"
)

type ConditionType string

type ConditionStatus string

const (
	ConditionTypeBMCContactable ConditionType = "Contactable"
	ConditionTypeBMCPowerState  ConditionType = "PowerState"
	ConditionTypeCompleted      ConditionType = "Completed"
	ConditionTypeFailed         ConditionType = "Failed"
	ConditionTypeRunning        ConditionType = "Running"

	ConditionStatusTrue    ConditionStatus = "True"
	ConditionStatusFalse   ConditionStatus = "False"
	ConditionStatusUnknown ConditionStatus = "Unknown"
	ConditionStatusOn      ConditionStatus = "On"
	ConditionStatusOff     ConditionStatus = "Off"
)

type Condition struct {
	// Type of the Job condition.
	Type ConditionType `json:"type"`

	// Status is the status of the Job condition.
	// Can be True or False.
	Status ConditionStatus `json:"status"`

	// Message represents human readable message indicating details about last transition.
	// +optional
	Message string `json:"message,omitempty"`

	// LastUpdateTime of the condition.
	LastUpdateTime metav1.Time `json:"lastUpdateTime,omitempty"`

	// ObservedGeneration is the generation of the BMC that was last observed by the controller.
	// It is used to determine if the condition is up to date with the latest changes.
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`
}

// HasCondition checks if the cType condition is present with status cStatus on a BMC.
func HasConditionStatus(existingConditions []Condition, ct ConditionType, cs ConditionStatus) bool {
	for _, c := range existingConditions {
		if c.Type == ct {
			return c.Status == cs
		}
	}

	return false
}

// SetCondition applies the condition to the resource's status. If the condition already exists, it is updated.
// This is a generic function that works with Job types.
func SetCondition(existingConditions []Condition, toAdd Condition) []Condition {
	if existingConditions == nil {
		existingConditions = []Condition{toAdd}
		return existingConditions
	}

	for i, c := range existingConditions {
		if c.Type == toAdd.Type {
			existingConditions[i] = toAdd
			return existingConditions
		}
	}

	existingConditions = append(existingConditions, toAdd)
	return existingConditions
}
