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

// TerzoRestorePhase summarizes the lifecycle state of a TerzoRestore.
// +kubebuilder:validation:Enum=Pending;Running;Succeeded;Failed
type TerzoRestorePhase string

const (
	TerzoRestorePhasePending   TerzoRestorePhase = "Pending"
	TerzoRestorePhaseRunning   TerzoRestorePhase = "Running"
	TerzoRestorePhaseSucceeded TerzoRestorePhase = "Succeeded"
	TerzoRestorePhaseFailed    TerzoRestorePhase = "Failed"
)

// TerzoRestoreSpec defines the desired state of TerzoRestore.
type TerzoRestoreSpec struct {
	// InstanceName is the name of the target Terzo instance in the same namespace.
	// IRREVERSIBLE: a restore operation cannot be retargeted to another Terzo instance.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="instanceName is immutable"
	InstanceName string `json:"instanceName"`

	// BackupName is the name of the TerzoBackup resource in the same namespace to restore from.
	// IRREVERSIBLE: the source backup artifact for a restore operation is immutable.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="backupName is immutable"
	BackupName string `json:"backupName"`
}

// TerzoRestoreStatus defines the observed state of TerzoRestore.
type TerzoRestoreStatus struct {
	// ObservedGeneration is the latest generation reconciled by the controller.
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`

	// Phase summarizes the current restore lifecycle state.
	Phase TerzoRestorePhase `json:"phase,omitempty"`

	// Conditions report progress, completion, and actionable failure reasons.
	// +listType=map
	// +listMapKey=type
	Conditions []metav1.Condition `json:"conditions,omitempty"`

	// RestoredFrom is the backup artifact path that was restored.
	RestoredFrom string `json:"restoredFrom,omitempty"`

	// CompletedAt records when the restore Job completed.
	CompletedAt *metav1.Time `json:"completedAt,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:printcolumn:name="Phase",type=string,JSONPath=`.status.phase`
// +kubebuilder:printcolumn:name="Instance",type=string,JSONPath=`.spec.instanceName`
// +kubebuilder:printcolumn:name="Restored From",type=string,JSONPath=`.status.restoredFrom`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`

// TerzoRestore is the Schema for the terzorestores API.
type TerzoRestore struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   TerzoRestoreSpec   `json:"spec,omitempty"`
	Status TerzoRestoreStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true

// TerzoRestoreList contains a list of TerzoRestore.
type TerzoRestoreList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []TerzoRestore `json:"items"`
}
