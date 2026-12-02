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

// TerzoPointInTimeSpec configures Point-in-Time Recovery (`terzo restore-pitr`, UC-PITR).
type TerzoPointInTimeSpec struct {
	// DatabaseName is the Terzo database to recover from the off-cluster DR archive.
	// +kubebuilder:validation:Pattern="^[A-Za-z][A-Za-z0-9_]*$"
	// +kubebuilder:validation:MaxLength=64
	DatabaseName string `json:"databaseName"`

	// TargetTime recovers strictly up to this RFC 3339 timestamp (mutually exclusive with targetLsn/targetLatest).
	// +optional
	TargetTime string `json:"targetTime,omitempty"`

	// TargetLSN recovers strictly up to this exact WAL LSN (mutually exclusive with targetTime/targetLatest).
	// +kubebuilder:validation:Minimum=1
	// +optional
	TargetLSN *int64 `json:"targetLsn,omitempty"`

	// TargetLatest recovers through the latest contiguous archived WAL LSN.
	// +optional
	TargetLatest bool `json:"targetLatest,omitempty"`

	// ArchiveStore overrides the source DR archive object store. When omitted, uses the
	// target Terzo instance's spec.backup.archiveStore or referenced TerzoBackup.spec.objectStore.
	// +optional
	ArchiveStore *TerzoObjectStoreSpec `json:"archiveStore,omitempty"`
}

// TerzoRestoreSpec defines the desired state of TerzoRestore.
// +kubebuilder:validation:XValidation:rule="(has(self.backupName) && size(self.backupName) > 0) || has(self.pointInTime)",message="either backupName or pointInTime must be specified"
// +kubebuilder:validation:XValidation:rule="has(self.backupName) == has(oldSelf.backupName) && (!has(self.backupName) || self.backupName == oldSelf.backupName)",message="backupName is immutable"
// +kubebuilder:validation:XValidation:rule="has(self.pointInTime) == has(oldSelf.pointInTime) && (!has(self.pointInTime) || self.pointInTime == oldSelf.pointInTime)",message="pointInTime is immutable"
type TerzoRestoreSpec struct {
	// InstanceName is the name of the target Terzo instance in the same namespace.
	// IRREVERSIBLE: a restore operation cannot be retargeted to another Terzo instance.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="instanceName is immutable"
	InstanceName string `json:"instanceName"`

	// BackupName is the name of the TerzoBackup resource in the same namespace to restore from.
	// Optional when spec.pointInTime is specified directly against an off-cluster DR archive.
	// IRREVERSIBLE: the source backup artifact for a restore operation is immutable.
	// +optional
	BackupName string `json:"backupName,omitempty"`

	// PointInTime configures Point-in-Time Recovery (`terzo restore-pitr`) replaying
	// archived WAL segments strictly up to targetTime, targetLsn, or targetLatest (UC-PITR).
	// Target Terzo instance must have spec.suspended=true before in-place PITR starts.
	// IRREVERSIBLE after creation.
	// +optional
	PointInTime *TerzoPointInTimeSpec `json:"pointInTime,omitempty"`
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

	// RestoredFrom is the backup artifact path or DR archive recovery reference that was restored.
	RestoredFrom string `json:"restoredFrom,omitempty"`

	// TargetDatabase reports the database recovered by a Point-in-Time Recovery run (PITR-8).
	TargetDatabase string `json:"targetDatabase,omitempty"`

	// RecoveryPoint reports the interpreted historical recovery target (e.g. time=..., lsn=..., latest) (PITR-1 / PITR-8).
	RecoveryPoint string `json:"recoveryPoint,omitempty"`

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
