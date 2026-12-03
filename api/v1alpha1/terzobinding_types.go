/*
Copyright 2026.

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

package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// TerzoBindingPhase summarizes the lifecycle state of a TerzoBinding (CSB-8 / DSB-7).
// +kubebuilder:validation:Enum=Pending;Ready;Revoking;Failed
type TerzoBindingPhase string

const (
	TerzoBindingPhasePending  TerzoBindingPhase = "Pending"
	TerzoBindingPhaseReady    TerzoBindingPhase = "Ready"
	TerzoBindingPhaseRevoking TerzoBindingPhase = "Revoking"
	TerzoBindingPhaseFailed   TerzoBindingPhase = "Failed"
)

// TerzoBindingType selects the binding credential strategy (CSB-2).
// +kubebuilder:validation:Enum=credential;credential-reference
type TerzoBindingType string

const (
	// TerzoBindingTypeCredential generates a distinct per-binding username and
	// cryptographically random password, grants scoped access on the Terzo instance,
	// verifies live access, and publishes a servicebinding.io-compatible consumer Secret.
	TerzoBindingTypeCredential TerzoBindingType = "credential"

	// TerzoBindingTypeCredentialReference adopts an existing same-namespace Secret
	// (spec.credentialsSecretRef.name with `username` and `password` keys), grants
	// scoped access on the Terzo instance, verifies live access, and publishes
	// connection metadata without duplicating raw password material unless needed.
	TerzoBindingTypeCredentialReference TerzoBindingType = "credential-reference" // #nosec G101 -- API enum value, not a secret.
)

// TerzoBindingRole selects the least-privilege Terzo access level (CSB-7).
// +kubebuilder:validation:Enum=read-only;read-write;database-admin;custom
type TerzoBindingRole string

const (
	TerzoBindingRoleReadOnly      TerzoBindingRole = "read-only"
	TerzoBindingRoleReadWrite     TerzoBindingRole = "read-write"
	TerzoBindingRoleDatabaseAdmin TerzoBindingRole = "database-admin"
	TerzoBindingRoleCustom        TerzoBindingRole = "custom"
)

// TerzoBindingEndpointMode selects whether consumers connect to the primary or read-only Service.
// +kubebuilder:validation:Enum=primary;read-only
type TerzoBindingEndpointMode string

const (
	TerzoBindingEndpointPrimary  TerzoBindingEndpointMode = "primary"
	TerzoBindingEndpointReadOnly TerzoBindingEndpointMode = "read-only"
)

// TerzoBindingCredentialsRef names an existing same-namespace Secret carrying
// `username` and `password` keys for `type: credential-reference` bindings.
type TerzoBindingCredentialsRef struct {
	// Name of the existing Secret in the same namespace.
	// +kubebuilder:validation:MinLength=1
	Name string `json:"name"`
}

// TerzoProvisionedServiceBinding exposes the Kubernetes Service Binding Specification
// (servicebinding.io) Provisioned Service duck-type `status.binding.name`.
type TerzoProvisionedServiceBinding struct {
	// Name is the consumer-facing Kubernetes Secret in the binding's namespace.
	Name string `json:"name"`
}

// TerzoBindingSpec defines the desired state of TerzoBinding (UC-CSB / UC-DSB).
// +kubebuilder:validation:XValidation:rule="(!has(self.type) || self.type == 'credential') ? !has(self.credentialsSecretRef) : has(self.credentialsSecretRef)",message="credentialsSecretRef is required when type is credential-reference and forbidden when type is credential"
// +kubebuilder:validation:XValidation:rule="(!has(self.role) || self.role != 'custom') ? (!has(self.customRights) || size(self.customRights) == 0) : (has(self.customRights) && size(self.customRights) > 0)",message="customRights is required when role is custom and forbidden otherwise"
// +kubebuilder:validation:XValidation:rule="has(self.type) == has(oldSelf.type) && (!has(self.type) || self.type == oldSelf.type)",message="type is immutable"
// +kubebuilder:validation:XValidation:rule="has(self.secretName) == has(oldSelf.secretName) && (!has(self.secretName) || self.secretName == oldSelf.secretName)",message="secretName is immutable"
// +kubebuilder:validation:XValidation:rule="has(self.credentialsSecretRef) == has(oldSelf.credentialsSecretRef) && (!has(self.credentialsSecretRef) || self.credentialsSecretRef == oldSelf.credentialsSecretRef)",message="credentialsSecretRef is immutable"
type TerzoBindingSpec struct {
	// InstanceName is the name of the target Terzo instance in the same namespace.
	// IRREVERSIBLE: a binding cannot be retargeted to a different Terzo instance.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="instanceName is immutable"
	InstanceName string `json:"instanceName"`

	// Type selects the binding strategy: `credential` (per-binding generated username
	// and random password, default) or `credential-reference` (adopts an existing
	// same-namespace Secret referenced by spec.credentialsSecretRef).
	// IRREVERSIBLE after creation.
	// +kubebuilder:validation:Enum=credential;credential-reference
	// +kubebuilder:default:=credential
	// +optional
	Type TerzoBindingType `json:"type,omitempty"`

	// Role selects the least-privilege Terzo access level (CSB-7). Defaults to
	// `read-only` so bindings never receive write or administrative privileges
	// implicitly. `files` and `all` host-filesystem rights are never granted.
	// +kubebuilder:validation:Enum=read-only;read-write;database-admin;custom
	// +kubebuilder:default:=read-only
	// +optional
	Role TerzoBindingRole `json:"role,omitempty"`

	// Database scopes the binding's Terzo rights to one database name (e.g. `TRIPS`)
	// or `*`. Required as an explicit database name for `role: database-admin`.
	// +kubebuilder:validation:Pattern="^(\\*|[A-Za-z][A-Za-z0-9_]*)$"
	// +kubebuilder:validation:MaxLength=64
	// +optional
	Database string `json:"database,omitempty"`

	// CustomRights specifies an explicit Terzo rights expression (e.g.
	// `read=SHARED write=TRIPS:VEHICLES_*`) when `role: custom`. Must use only
	// `read=`, `write=`, and `create=` clauses; `files` and `all` are rejected.
	// +kubebuilder:validation:MaxLength=256
	// +optional
	CustomRights string `json:"customRights,omitempty"`

	// SecretName overrides the published consumer-facing Secret name in this
	// namespace. Defaults to `<bindingName>-binding`. IRREVERSIBLE after creation.
	// +kubebuilder:validation:MaxLength=253
	// +optional
	SecretName string `json:"secretName,omitempty"`

	// CredentialsSecretRef references an existing same-namespace Secret carrying
	// `username` and `password` keys when `type: credential-reference`.
	// IRREVERSIBLE after creation.
	// +optional
	CredentialsSecretRef *TerzoBindingCredentialsRef `json:"credentialsSecretRef,omitempty"`

	// EndpointMode selects whether the published binding endpoint points to the
	// primary Service (`primary`, default) or the read-only Service (`read-only`,
	// `<instance>-ro`, for HA Standbys or stateless read replicas).
	// +kubebuilder:validation:Enum=primary;read-only
	// +kubebuilder:default:=primary
	// +optional
	EndpointMode TerzoBindingEndpointMode `json:"endpointMode,omitempty"`

	// RotationGeneration triggers an in-place per-binding password rotation whenever
	// incremented on a `type: credential` binding (Layer 2 credential lifecycle).
	// +kubebuilder:validation:Minimum=0
	// +optional
	RotationGeneration int64 `json:"rotationGeneration,omitempty"`
}

// TerzoBindingStatus defines the observed state of TerzoBinding (CSB-8 / DSB-7).
type TerzoBindingStatus struct {
	// ObservedGeneration is the latest metadata.generation reconciled by the controller.
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`

	// Phase summarizes the current binding lifecycle state.
	Phase TerzoBindingPhase `json:"phase,omitempty"`

	// BindingType reflects the active binding strategy (`credential` or `credential-reference`).
	BindingType TerzoBindingType `json:"bindingType,omitempty"`

	// Username is the distinct Terzo principal granted by this binding (never carries passwords).
	Username string `json:"username,omitempty"`

	// EffectiveRights is the canonical Terzo rights expression currently granted on the backend.
	EffectiveRights string `json:"effectiveRights,omitempty"`

	// SecretName is the name of the consumer-facing binding Secret in this namespace.
	SecretName string `json:"secretName,omitempty"`

	// Binding conforms to the Kubernetes Service Binding Specification (servicebinding.io)
	// Provisioned Service duck-type (`status.binding.name`).
	// +optional
	Binding *TerzoProvisionedServiceBinding `json:"binding,omitempty"`

	// Endpoint is the published Arrow Flight SQL URI (`grpc://` or `grpc+tls://`).
	Endpoint string `json:"endpoint,omitempty"`

	// BackendGranted reports whether the Terzo instance has granted and live-verified
	// this binding's principal (CSB-5, separate from consumer Secret publication).
	BackendGranted bool `json:"backendGranted,omitempty"`

	// Published reports whether the consumer-facing binding Secret has been written
	// and synchronized (CSB-6, separate from service-side grant).
	Published bool `json:"published,omitempty"`

	// Revoked reports whether backend revocation and residual-access verification
	// completed during deletion (DSB-3 / DSB-6).
	Revoked bool `json:"revoked,omitempty"`

	// ObservedRotationGeneration records the last completed spec.rotationGeneration.
	ObservedRotationGeneration int64 `json:"observedRotationGeneration,omitempty"`

	// RotatedAt records the timestamp of the initial grant or latest credential rotation.
	// +optional
	RotatedAt *metav1.Time `json:"rotatedAt,omitempty"`

	// Conditions report Available, Progressing, and Degraded status with actionable reasons.
	// +listType=map
	// +listMapKey=type
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:printcolumn:name="Phase",type=string,JSONPath=`.status.phase`
// +kubebuilder:printcolumn:name="Instance",type=string,JSONPath=`.spec.instanceName`
// +kubebuilder:printcolumn:name="Type",type=string,JSONPath=`.status.bindingType`
// +kubebuilder:printcolumn:name="Rights",type=string,JSONPath=`.status.effectiveRights`
// +kubebuilder:printcolumn:name="Secret",type=string,JSONPath=`.status.secretName`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`

// TerzoBinding is the Schema for the terzobindings API (UC-CSB / UC-DSB).
type TerzoBinding struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   TerzoBindingSpec   `json:"spec,omitempty"`
	Status TerzoBindingStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true

// TerzoBindingList contains a list of TerzoBinding.
type TerzoBindingList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []TerzoBinding `json:"items"`
}
