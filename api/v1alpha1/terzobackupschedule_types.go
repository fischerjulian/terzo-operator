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

// TerzoBackupSchedulePhase summarizes the operational state of a TerzoBackupSchedule.
// +kubebuilder:validation:Enum=Active;Paused;Degraded
type TerzoBackupSchedulePhase string

const (
	TerzoBackupSchedulePhaseActive   TerzoBackupSchedulePhase = "Active"
	TerzoBackupSchedulePhasePaused   TerzoBackupSchedulePhase = "Paused"
	TerzoBackupSchedulePhaseDegraded TerzoBackupSchedulePhase = "Degraded"
)

// TerzoBackupConcurrencyPolicy controls how colliding scheduled backup windows
// are handled while an earlier scheduled TerzoBackup is still non-terminal.
// +kubebuilder:validation:Enum=Forbid;Skip
type TerzoBackupConcurrencyPolicy string

const (
	// TerzoBackupConcurrencyPolicyForbid blocks starting a new backup while an
	// earlier scheduled backup is still running and triggers once it finishes
	// (subject to startingDeadlineSeconds).
	TerzoBackupConcurrencyPolicyForbid TerzoBackupConcurrencyPolicy = "Forbid"
	// TerzoBackupConcurrencyPolicySkip skips the colliding window, increments
	// status.skippedCount, emits ScheduledBackupSkipped, and advances to the
	// next cron window.
	TerzoBackupConcurrencyPolicySkip TerzoBackupConcurrencyPolicy = "Skip"
)

const (
	// ConditionScheduleActive indicates whether the schedule definition is valid
	// and currently active (False when paused, invalid, or missing prerequisites).
	ConditionScheduleActive = "ScheduleActive"
	// ConditionFresh indicates whether backup freshness is trustworthy based on
	// the latest successful scheduled backup and consecutive failure posture (SBK-7/SBK-8).
	ConditionFresh = "Fresh"
)

// TerzoBackupTemplateSpec defines the TerzoBackup spec stamped out for every
// scheduled run (SBK-4).
// +kubebuilder:validation:XValidation:rule="(has(self.storageClaimName) && size(self.storageClaimName) > 0) || has(self.objectStore)",message="either backupTemplate.storageClaimName or backupTemplate.objectStore must be specified"
// +kubebuilder:validation:XValidation:rule="!has(self.objectStore) || (has(self.databaseName) && size(self.databaseName) > 0)",message="backupTemplate.databaseName is required when backupTemplate.objectStore is set"
type TerzoBackupTemplateSpec struct {
	// StorageClaimName is the PersistentVolumeClaim where PVC-based scheduled
	// backup archives are written. Required unless objectStore is set.
	// +optional
	StorageClaimName string `json:"storageClaimName,omitempty"`

	// ObjectStore targets an off-cluster object store (s3://, gs://, az://, file://)
	// for scheduled MVCC DR base backups (`terzo dr-backup`). Requires databaseName.
	// +optional
	ObjectStore *TerzoObjectStoreSpec `json:"objectStore,omitempty"`

	// DeletionPolicy controls whether pruning or deleting a scheduled TerzoBackup
	// retains its PVC archive (Retain, default per DL-002) or runs an owned cleanup
	// Job to remove /backup/<name>.tar.gz (Delete). Active restores remain guarded
	// under both policies (DBK-2).
	// +kubebuilder:validation:Enum=Retain;Delete
	// +kubebuilder:default:=Retain
	// +optional
	DeletionPolicy TerzoBackupDeletionPolicy `json:"deletionPolicy,omitempty"`

	// DatabaseName, when set, exports a transactionally consistent online redb
	// MVCC snapshot of the named database (`backup database to ...`).
	// +kubebuilder:validation:Pattern="^[A-Za-z][A-Za-z0-9_]*$"
	// +kubebuilder:validation:MaxLength=64
	// +optional
	DatabaseName string `json:"databaseName,omitempty"`
}

// TerzoBackupRetentionSpec controls bounded history pruning for scheduled
// TerzoBackup resources (SBK-6).
type TerzoBackupRetentionSpec struct {
	// SuccessfulBackupsHistoryLimit is the number of most recent Succeeded
	// scheduled TerzoBackup CRs to retain (minimum 1 so retention never wipes
	// the last known-good backup automatically).
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:default:=5
	// +optional
	SuccessfulBackupsHistoryLimit *int32 `json:"successfulBackupsHistoryLimit,omitempty"`

	// FailedBackupsHistoryLimit is the number of most recent Failed scheduled
	// TerzoBackup CRs to retain for post-mortem auditability.
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:default:=3
	// +optional
	FailedBackupsHistoryLimit *int32 `json:"failedBackupsHistoryLimit,omitempty"`

	// MaxAgeSeconds optionally prunes Succeeded scheduled TerzoBackup CRs older
	// than this duration in seconds, always preserving at least the single newest
	// Succeeded backup so safety posture is never silently emptied.
	// +kubebuilder:validation:Minimum=60
	// +optional
	MaxAgeSeconds *int64 `json:"maxAgeSeconds,omitempty"`
}

// TerzoBackupScheduleSpec defines the desired recurring backup policy (UC-SBK).
type TerzoBackupScheduleSpec struct {
	// InstanceName is the name of the target Terzo instance in the same namespace.
	// IRREVERSIBLE: a backup schedule is permanently bound to its target Terzo instance.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="instanceName is immutable"
	InstanceName string `json:"instanceName"`

	// Schedule is a standard 5-field cron expression ("minute hour dom month dow")
	// or preset (@hourly, @daily, @weekly, @monthly) evaluated in spec.timeZone (SBK-1).
	// +kubebuilder:validation:MinLength=1
	Schedule string `json:"schedule"`

	// TimeZone is an optional IANA timezone name (e.g. "UTC", "Europe/Berlin") used
	// to evaluate spec.schedule. Defaults to "UTC".
	// +kubebuilder:default:="UTC"
	// +optional
	TimeZone string `json:"timeZone,omitempty"`

	// Suspended pauses new scheduled backup runs cleanly without deleting existing
	// backups or losing schedule history (SBK-3).
	// +kubebuilder:default:=false
	// +optional
	Suspended bool `json:"suspended,omitempty"`

	// ConcurrencyPolicy controls how colliding scheduled windows behave while a
	// prior scheduled TerzoBackup is still non-terminal: Forbid (default) or Skip (SBK-5).
	// +kubebuilder:validation:Enum=Forbid;Skip
	// +kubebuilder:default:=Forbid
	// +optional
	ConcurrencyPolicy TerzoBackupConcurrencyPolicy `json:"concurrencyPolicy,omitempty"`

	// StartingDeadlineSeconds is an optional grace window (in seconds) for starting
	// a due backup run after its scheduled minute. If a due window is older than
	// startingDeadlineSeconds (e.g. due to controller downtime or instance suspension),
	// the window is recorded as missed rather than executing a stale backlog (SBK-5).
	// +kubebuilder:validation:Minimum=10
	// +optional
	StartingDeadlineSeconds *int64 `json:"startingDeadlineSeconds,omitempty"`

	// FreshnessThresholdSeconds optionally overrides the maximum allowed age (in seconds)
	// of the latest Succeeded scheduled backup before Fresh transitions to False (BackupStale)
	// and Phase becomes Degraded. When omitted, defaults to max(120s, 2 * cadence) (SBK-7).
	// +kubebuilder:validation:Minimum=60
	// +optional
	FreshnessThresholdSeconds *int64 `json:"freshnessThresholdSeconds,omitempty"`

	// MaxConsecutiveFailures sets the threshold at which repeated failed scheduled
	// backups degrade the schedule's Fresh and Degraded signals (SBK-8).
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:default:=2
	// +optional
	MaxConsecutiveFailures *int32 `json:"maxConsecutiveFailures,omitempty"`

	// BackupTemplate defines the TerzoBackup spec instantiated for each scheduled run.
	BackupTemplate TerzoBackupTemplateSpec `json:"backupTemplate"`

	// Retention configures bounded history pruning for scheduled TerzoBackup CRs (SBK-6).
	// +optional
	Retention TerzoBackupRetentionSpec `json:"retention,omitempty"`
}

// TerzoScheduledBackupRecord captures one recent scheduled run for auditability (SBK-9).
type TerzoScheduledBackupRecord struct {
	// Name is the deterministic TerzoBackup resource name.
	Name string `json:"name"`

	// ScheduledFor is the intended trigger timestamp for this run.
	ScheduledFor metav1.Time `json:"scheduledFor"`

	// Phase is the observed TerzoBackupPhase of this run.
	Phase TerzoBackupPhase `json:"phase,omitempty"`

	// CompletedAt records when this backup reached a terminal phase, if applicable.
	CompletedAt *metav1.Time `json:"completedAt,omitempty"`

	// ArtifactPath records the archive path once the backup succeeds.
	ArtifactPath string `json:"artifactPath,omitempty"`
}

// TerzoBackupScheduleStatus surfaces schedule posture, freshness, retention, and
// run history (SBK-2..SBK-9).
type TerzoBackupScheduleStatus struct {
	// ObservedGeneration is the latest generation reconciled by the controller.
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`

	// Phase summarizes the schedule posture: Active, Paused, or Degraded.
	Phase TerzoBackupSchedulePhase `json:"phase,omitempty"`

	// Conditions report ScheduleActive, Fresh, Progressing, and Degraded posture.
	// +listType=map
	// +listMapKey=type
	Conditions []metav1.Condition `json:"conditions,omitempty"`

	// LastScheduleTime is the most recent scheduled window timestamp evaluated/triggered.
	LastScheduleTime *metav1.Time `json:"lastScheduleTime,omitempty"`

	// NextScheduleTime is the next intended execution timestamp (omitted when Paused or invalid).
	NextScheduleTime *metav1.Time `json:"nextScheduleTime,omitempty"`

	// LastBackupName is the most recently instantiated scheduled TerzoBackup name.
	LastBackupName string `json:"lastBackupName,omitempty"`

	// LastSuccessfulTime records the completion timestamp of the latest Succeeded backup.
	LastSuccessfulTime *metav1.Time `json:"lastSuccessfulTime,omitempty"`

	// LastSuccessfulBackupName is the name of the latest Succeeded scheduled TerzoBackup.
	LastSuccessfulBackupName string `json:"lastSuccessfulBackupName,omitempty"`

	// LastFailedTime records when the latest Failed scheduled backup failed.
	LastFailedTime *metav1.Time `json:"lastFailedTime,omitempty"`

	// LastFailedBackupName is the name of the latest Failed scheduled TerzoBackup.
	LastFailedBackupName string `json:"lastFailedBackupName,omitempty"`

	// ActiveBackup is the name of a currently non-terminal scheduled TerzoBackup, if any.
	ActiveBackup string `json:"activeBackup,omitempty"`

	// ConsecutiveFailures counts consecutive Failed scheduled runs since the last Succeeded run.
	ConsecutiveFailures int32 `json:"consecutiveFailures,omitempty"`

	// TotalScheduled is the cumulative count of scheduled TerzoBackup CRs instantiated.
	TotalScheduled int64 `json:"totalScheduled,omitempty"`

	// MissedCount is the cumulative count of scheduled windows missed beyond startingDeadlineSeconds
	// or skipped over due to controller downtime.
	MissedCount int64 `json:"missedCount,omitempty"`

	// LastMissedTime is the timestamp of the most recent missed scheduled window.
	LastMissedTime *metav1.Time `json:"lastMissedTime,omitempty"`

	// SkippedCount is the cumulative count of scheduled windows skipped due to ConcurrencyPolicy=Skip
	// or a suspended target Terzo instance.
	SkippedCount int64 `json:"skippedCount,omitempty"`

	// PrunedCount is the cumulative count of scheduled TerzoBackup CRs deleted by retention policy.
	PrunedCount int64 `json:"prunedCount,omitempty"`

	// LastPrunedBackup is the name of the most recently pruned scheduled TerzoBackup CR.
	LastPrunedBackup string `json:"lastPrunedBackup,omitempty"`

	// RetainedSuccessful is the current count of retained Succeeded scheduled TerzoBackup CRs.
	RetainedSuccessful int32 `json:"retainedSuccessful,omitempty"`

	// RetainedFailed is the current count of retained Failed scheduled TerzoBackup CRs.
	RetainedFailed int32 `json:"retainedFailed,omitempty"`

	// RecentRuns lists up to the 10 most recent scheduled runs (newest first) for auditability (SBK-9).
	RecentRuns []TerzoScheduledBackupRecord `json:"recentRuns,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:printcolumn:name="Phase",type=string,JSONPath=`.status.phase`
// +kubebuilder:printcolumn:name="Instance",type=string,JSONPath=`.spec.instanceName`
// +kubebuilder:printcolumn:name="Schedule",type=string,JSONPath=`.spec.schedule`
// +kubebuilder:printcolumn:name="NextRun",type=date,JSONPath=`.status.nextScheduleTime`
// +kubebuilder:printcolumn:name="LastSuccess",type=date,JSONPath=`.status.lastSuccessfulTime`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`

// TerzoBackupSchedule is the Schema for the terzobackupschedules API.
type TerzoBackupSchedule struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   TerzoBackupScheduleSpec   `json:"spec,omitempty"`
	Status TerzoBackupScheduleStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true

// TerzoBackupScheduleList contains a list of TerzoBackupSchedule.
type TerzoBackupScheduleList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []TerzoBackupSchedule `json:"items"`
}
