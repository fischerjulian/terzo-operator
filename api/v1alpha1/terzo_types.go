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
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// TerzoPhase is a concise summary of the instance lifecycle.
// +kubebuilder:validation:Enum=Pending;Progressing;Ready;Suspended;Degraded
type TerzoPhase string

const (
	TerzoPhasePending     TerzoPhase = "Pending"
	TerzoPhaseProgressing TerzoPhase = "Progressing"
	TerzoPhaseReady       TerzoPhase = "Ready"
	TerzoPhaseSuspended   TerzoPhase = "Suspended"
	TerzoPhaseDegraded    TerzoPhase = "Degraded"
)

const (
	ConditionAvailable   = "Available"
	ConditionProgressing = "Progressing"
	ConditionDegraded    = "Degraded"
)

// TerzoStorageSpec configures the durable database volume.
type TerzoStorageSpec struct {
	// Size is the requested persistent volume capacity.
	// +kubebuilder:default:="10Gi"
	Size resource.Quantity `json:"size,omitempty"`

	// StorageClassName selects a StorageClass. Omit it to use the cluster default.
	// An explicit empty string disables dynamic provisioning.
	// +optional
	StorageClassName *string `json:"storageClassName,omitempty"`

	// RetentionPolicy controls whether the StatefulSet's dynamically provisioned
	// PersistentVolumeClaim is retained or deleted when the Terzo instance is deleted.
	// +kubebuilder:validation:Enum=Retain;Delete
	// +kubebuilder:default:=Retain
	RetentionPolicy appsv1.PersistentVolumeClaimRetentionPolicyType `json:"retentionPolicy,omitempty"`
}

// TerzoServiceSpec configures the client-facing Service.
type TerzoServiceSpec struct {
	// Type controls how clients reach the instance.
	// +kubebuilder:validation:Enum=ClusterIP;NodePort;LoadBalancer
	// +kubebuilder:default:=ClusterIP
	Type corev1.ServiceType `json:"type,omitempty"`
}

// TerzoSpec defines the desired state of Terzo.
type TerzoSpec struct {
	// Image is a Terzo server container image. Pin a digest for production.
	// +kubebuilder:validation:MinLength=1
	Image string `json:"image"`

	// ImagePullPolicy controls when Kubernetes pulls the Terzo image.
	// +kubebuilder:validation:Enum=Always;Never;IfNotPresent
	// +kubebuilder:default:=IfNotPresent
	ImagePullPolicy corev1.PullPolicy `json:"imagePullPolicy,omitempty"`

	// Storage configures the durable database volume.
	// IRREVERSIBLE: storage size and class cannot be mutated in place in v1alpha1.
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="storage is immutable in v1alpha1; create a new Terzo instance to change it"
	// +optional
	Storage TerzoStorageSpec `json:"storage,omitempty"`

	// Suspended pauses the Terzo server workload by scaling its StatefulSet to zero
	// replicas while preserving the durable data PersistentVolumeClaim and Services.
	// +kubebuilder:default:=false
	// +optional
	Suspended bool `json:"suspended,omitempty"`

	// Resources declares CPU and memory requests and limits for Terzo.
	// +optional
	Resources corev1.ResourceRequirements `json:"resources,omitempty"`

	// Service configures the client-facing Service.
	// +optional
	Service TerzoServiceSpec `json:"service,omitempty"`

	// FlightPort is the Arrow Flight SQL port.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=65535
	// +kubebuilder:default:=50051
	FlightPort int32 `json:"flightPort,omitempty"`

	// SecondoPort is the SECONDO-compatible protocol port.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=65535
	// +kubebuilder:default:=1234
	SecondoPort int32 `json:"secondoPort,omitempty"`

	// UsersSecretName references a Secret containing a users.txt key generated
	// with `terzo --passwd`. When omitted, Terzo serves without authentication.
	// +optional
	UsersSecretName string `json:"usersSecretName,omitempty"`

	// TLSSecretName references a TLS Secret containing tls.crt and tls.key.
	// When set, Arrow Flight SQL is served with TLS.
	// +optional
	TLSSecretName string `json:"tlsSecretName,omitempty"`
}

// TerzoStatus defines the observed state of Terzo.
type TerzoStatus struct {
	// ObservedGeneration is the latest generation reconciled by the controller.
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`

	// Phase summarizes the current lifecycle state.
	Phase TerzoPhase `json:"phase,omitempty"`

	// Conditions report progress, availability, and actionable failure reasons.
	// +listType=map
	// +listMapKey=type
	Conditions []metav1.Condition `json:"conditions,omitempty"`

	// ReadyReplicas is the number of ready Terzo Pods.
	ReadyReplicas int32 `json:"readyReplicas,omitempty"`

	// ServiceName is the client-facing Kubernetes Service.
	ServiceName string `json:"serviceName,omitempty"`

	// FlightEndpoint is the in-cluster Arrow Flight SQL endpoint.
	FlightEndpoint string `json:"flightEndpoint,omitempty"`

	// SecondoEndpoint is the in-cluster SECONDO protocol endpoint.
	SecondoEndpoint string `json:"secondoEndpoint,omitempty"`

	// EffectiveImage reports the converged StatefulSet workload image (or the
	// initial requested image before first readiness).
	EffectiveImage string `json:"effectiveImage,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:printcolumn:name="Phase",type=string,JSONPath=`.status.phase`
// +kubebuilder:printcolumn:name="Ready",type=integer,JSONPath=`.status.readyReplicas`
// +kubebuilder:printcolumn:name="Flight Endpoint",type=string,JSONPath=`.status.flightEndpoint`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`

// Terzo is the Schema for the terzoes API.
type Terzo struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   TerzoSpec   `json:"spec,omitempty"`
	Status TerzoStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true

// TerzoList contains a list of Terzo.
type TerzoList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []Terzo `json:"items"`
}
