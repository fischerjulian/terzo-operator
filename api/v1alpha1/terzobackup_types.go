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

// TerzoBackupPhase summarizes the lifecycle state of a TerzoBackup.
// +kubebuilder:validation:Enum=Pending;Running;Succeeded;Failed
type TerzoBackupPhase string

const (
	TerzoBackupPhasePending   TerzoBackupPhase = "Pending"
	TerzoBackupPhaseRunning   TerzoBackupPhase = "Running"
	TerzoBackupPhaseSucceeded TerzoBackupPhase = "Succeeded"
	TerzoBackupPhaseFailed    TerzoBackupPhase = "Failed"
)

// TerzoBackupDeletionPolicy controls whether the backup archive on the PVC is
// retained or removed by a cleanup Job when the TerzoBackup resource is deleted.
// +kubebuilder:validation:Enum=Retain;Delete
type TerzoBackupDeletionPolicy string

const (
	TerzoBackupDeletionPolicyRetain TerzoBackupDeletionPolicy = "Retain"
	TerzoBackupDeletionPolicyDelete TerzoBackupDeletionPolicy = "Delete"
)

// TerzoBackupSpec defines the desired state of TerzoBackup.
// +kubebuilder:validation:XValidation:rule="(has(self.storageClaimName) && size(self.storageClaimName) > 0) || has(self.objectStore)",message="either storageClaimName or objectStore must be specified"
// +kubebuilder:validation:XValidation:rule="has(self.storageClaimName) == has(oldSelf.storageClaimName) && (!has(self.storageClaimName) || self.storageClaimName == oldSelf.storageClaimName)",message="storageClaimName is immutable"
// +kubebuilder:validation:XValidation:rule="has(self.objectStore) == has(oldSelf.objectStore) && (!has(self.objectStore) || self.objectStore == oldSelf.objectStore)",message="objectStore is immutable"
type TerzoBackupSpec struct {
	// InstanceName is the name of the Terzo instance in the same namespace to back up.
	// IRREVERSIBLE: a backup record is permanently bound to its source Terzo instance.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="instanceName is immutable"
	InstanceName string `json:"instanceName"`

	// StorageClaimName is the PersistentVolumeClaim where the PVC-based backup archive is written.
	// Required unless spec.objectStore is configured for off-cluster DR backups.
	// IRREVERSIBLE: the target backup PVC cannot be changed after creation.
	// +optional
	StorageClaimName string `json:"storageClaimName,omitempty"`

	// ObjectStore targets an off-cluster object store (s3://, gs://, az://, file://) for
	// MVCC DR base backups (`terzo dr-backup`), including deduplicated Tier-2 Parquet segments.
	// Requires spec.databaseName to be set. IRREVERSIBLE after creation.
	// +optional
	ObjectStore *TerzoObjectStoreSpec `json:"objectStore,omitempty"`

	// DeletionPolicy controls whether deleting the TerzoBackup CR retains the
	// archive on the backup PVC (Retain, default) or runs a cleanup Job to remove
	// /backup/<name>.tar.gz before releasing the finalizer (Delete). Under both
	// policies, the database.terzo.io/backup-cleanup finalizer blocks deletion
	// while any TerzoRestore referencing this backup is active.
	// +kubebuilder:validation:Enum=Retain;Delete
	// +kubebuilder:default:=Retain
	// +optional
	DeletionPolicy TerzoBackupDeletionPolicy `json:"deletionPolicy,omitempty"`

	// DatabaseName, when set, exports a transactionally consistent online redb
	// MVCC snapshot of the named database (`backup database to ...`) into
	// <DATABASE>/data.redb inside /backup/<name>.tar.gz so TerzoRestore restores
	// it directly. When omitted, archives /var/lib/terzo.
	// +kubebuilder:validation:Pattern="^[A-Za-z][A-Za-z0-9_]*$"
	// +kubebuilder:validation:MaxLength=64
	// +optional
	DatabaseName string `json:"databaseName,omitempty"`

	// StuckCleanupWarningSeconds overrides the elapsed deletion duration in seconds
	// after which an incomplete backup cleanup emits a CleanupStuck Warning event
	// and condition without ever dropping finalizers early (DS-24 Entry 8; default 600s = 10m).
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:default:=600
	// +optional
	StuckCleanupWarningSeconds *int32 `json:"stuckCleanupWarningSeconds,omitempty"`
}

// TerzoBackupStatus defines the observed state of TerzoBackup.
type TerzoBackupStatus struct {
	// ObservedGeneration is the latest generation reconciled by the controller.
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`

	// Phase summarizes the current backup lifecycle state.
	Phase TerzoBackupPhase `json:"phase,omitempty"`

	// Conditions report progress, completion, and actionable failure reasons.
	// +listType=map
	// +listMapKey=type
	Conditions []metav1.Condition `json:"conditions,omitempty"`

	// ArtifactPath is the archive path on the backup PVC once the backup succeeds.
	ArtifactPath string `json:"artifactPath,omitempty"`

	// CompletedAt records when the backup Job completed.
	CompletedAt *metav1.Time `json:"completedAt,omitempty"`

	// EffectiveStuckCleanupWarningSeconds records the active stuck-cleanup warning
	// threshold in seconds (DS-24 Entry 8; default 600).
	EffectiveStuckCleanupWarningSeconds int32 `json:"effectiveStuckCleanupWarningSeconds,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:printcolumn:name="Phase",type=string,JSONPath=`.status.phase`
// +kubebuilder:printcolumn:name="Instance",type=string,JSONPath=`.spec.instanceName`
// +kubebuilder:printcolumn:name="Artifact",type=string,JSONPath=`.status.artifactPath`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`

// TerzoBackup is the Schema for the terzobackups API.
type TerzoBackup struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   TerzoBackupSpec   `json:"spec,omitempty"`
	Status TerzoBackupStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true

// TerzoBackupList contains a list of TerzoBackup.
type TerzoBackupList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []TerzoBackup `json:"items"`
}
