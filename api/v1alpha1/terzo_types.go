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
	ConditionAvailable             = "Available"
	ConditionProgressing           = "Progressing"
	ConditionDegraded              = "Degraded"
	ConditionMaintenanceWindowOpen = "MaintenanceWindowOpen"
	ConditionMaintenanceDeferred   = "MaintenanceDeferred"
)

// TerzoMaintenanceOverrideClass classifies an explicit out-of-window override (MWM-4).
// +kubebuilder:validation:Enum=security-override;emergency-override
type TerzoMaintenanceOverrideClass string

const (
	TerzoMaintenanceOverrideSecurity  TerzoMaintenanceOverrideClass = "security-override"
	TerzoMaintenanceOverrideEmergency TerzoMaintenanceOverrideClass = "emergency-override"
)

// TerzoMaintenanceOverrideSpec authorizes an audited out-of-window disruptive
// rollout for a specific CR generation or Secret rotation (MWM-4 / MWM-5).
type TerzoMaintenanceOverrideSpec struct {
	// Class identifies the override category: security-override (e.g. KEV/CVE
	// fast-track) or emergency-override (explicit operator incident decision).
	// +kubebuilder:validation:Enum=security-override;emergency-override
	Class TerzoMaintenanceOverrideClass `json:"class"`

	// Reason records the CVE reference, KEV listing, or operator rationale.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=256
	Reason string `json:"reason"`

	// Actor identifies the human or automation authorizing the override.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=128
	Actor string `json:"actor"`

	// Generation authorizes bypassing a closed maintenance window for CR specs
	// up to and including this metadata.generation value.
	// +kubebuilder:validation:Minimum=1
	// +optional
	Generation int64 `json:"generation,omitempty"`

	// SecretHash optionally authorizes bypassing a closed maintenance window for
	// a specific metadata-only Secret rotation hash.
	// +optional
	SecretHash string `json:"secretHash,omitempty"`
}

// TerzoMaintenanceWindowSpec declares when disruptive operations (image
// upgrades, resource/config changes, routine Secret rotations) are permitted
// on this Terzo instance (UC-MWM / MWM-1..MWM-10).
// +kubebuilder:validation:XValidation:rule="!self.enabled || (has(self.schedule) && size(self.schedule) > 0)",message="maintenanceWindow.schedule is required when maintenanceWindow.enabled is true"
// +kubebuilder:validation:XValidation:rule="!self.enabled || (has(self.timeZone) && size(self.timeZone) > 0)",message="maintenanceWindow.timeZone must be explicitly set when maintenanceWindow.enabled is true (MWM-10)"
type TerzoMaintenanceWindowSpec struct {
	// Enabled activates maintenance-window deferral for disruptive updates.
	// When false or omitted on development-class instances, updates apply
	// immediately (explicitly surfaced as the platform default per MWM-8).
	// +kubebuilder:default:=false
	Enabled bool `json:"enabled"`

	// Schedule is a 5-field POSIX cron expression ("minute hour dom month dow")
	// or preset (@hourly, @daily, @weekly, @monthly) defining when each
	// maintenance window opens in spec.maintenanceWindow.timeZone.
	// +optional
	Schedule string `json:"schedule,omitempty"`

	// DurationMinutes is the length of each maintenance window in minutes (default 60).
	// +kubebuilder:validation:Minimum=5
	// +kubebuilder:validation:Maximum=1440
	// +kubebuilder:default:=60
	// +optional
	DurationMinutes int32 `json:"durationMinutes,omitempty"`

	// TimeZone is an explicit IANA timezone name (e.g. "UTC", "Europe/Berlin")
	// used to evaluate schedule boundaries including DST transitions (MWM-10).
	// +optional
	TimeZone string `json:"timeZone,omitempty"`

	// BlockScheduledBackups coordinates with TerzoBackupSchedule (MWM-7): when
	// true (default when enabled=true), scheduled backup triggers defer while
	// this maintenance window is open to avoid colliding with rollouts.
	// +optional
	BlockScheduledBackups *bool `json:"blockScheduledBackups,omitempty"`

	// Override authorizes an audited security-override or emergency-override
	// rollout outside the declared maintenance window (MWM-4 / MWM-5).
	// +optional
	Override *TerzoMaintenanceOverrideSpec `json:"override,omitempty"`
}

// TerzoDeferredOperation describes one disruptive change waiting for the next
// maintenance window (MWM-6).
type TerzoDeferredOperation struct {
	// Class names the disruptive operation class (image-upgrade, resource-change,
	// secret-rotation, configuration-change).
	Class string `json:"class"`

	// Summary gives an operator-readable summary of the pending change.
	Summary string `json:"summary"`

	// Routing records the classification policy applied (window-respecting).
	Routing string `json:"routing"`

	// WaitingSince records when this deferred operation was first queued.
	WaitingSince metav1.Time `json:"waitingSince"`
}

// TerzoMaintenanceOverrideRecord captures an audited out-of-window override (MWM-5).
type TerzoMaintenanceOverrideRecord struct {
	// AppliedAt records when the override took effect.
	AppliedAt metav1.Time `json:"appliedAt"`

	// Generation records the Terzo CR metadata.generation at override time.
	Generation int64 `json:"generation"`

	// Class records the override classification (security-override, emergency-override).
	Class string `json:"class"`

	// Reason records the CVE reference, expiry trigger, or operator decision.
	Reason string `json:"reason"`

	// Actor identifies who or what triggered the override.
	Actor string `json:"actor"`

	// Operations lists the disruptive operation classes dispatched by this override.
	Operations []string `json:"operations,omitempty"`
}

// TerzoMaintenanceWindowStatus surfaces the live maintenance-window evaluation,
// deferred operations, and override audit trail (MWM-5 / MWM-6 / MWM-8).
type TerzoMaintenanceWindowStatus struct {
	// Enabled is true when maintenance-window deferral is active on this instance.
	Enabled bool `json:"enabled"`

	// EffectiveSchedule reports the declared cron schedule or platform default posture.
	EffectiveSchedule string `json:"effectiveSchedule,omitempty"`

	// EffectiveTimeZone reports the evaluated IANA timezone.
	EffectiveTimeZone string `json:"effectiveTimeZone,omitempty"`

	// DurationMinutes reports the active window duration in minutes.
	DurationMinutes int32 `json:"durationMinutes,omitempty"`

	// WindowOpen is true when the current evaluation timestamp lies inside an open window.
	WindowOpen bool `json:"windowOpen"`

	// CurrentWindowEnd reports when the currently open window closes, if WindowOpen is true.
	CurrentWindowEnd *metav1.Time `json:"currentWindowEnd,omitempty"`

	// NextWindowStart reports when the next maintenance window opens.
	NextWindowStart *metav1.Time `json:"nextWindowStart,omitempty"`

	// NextWindowEnd reports when the next maintenance window closes.
	NextWindowEnd *metav1.Time `json:"nextWindowEnd,omitempty"`

	// PendingOperations lists all disruptive operations currently deferred for the next window.
	PendingOperations []TerzoDeferredOperation `json:"pendingOperations,omitempty"`

	// OverrideAuditTrail retains up to the 10 most recent out-of-window overrides (newest first).
	OverrideAuditTrail []TerzoMaintenanceOverrideRecord `json:"overrideAuditTrail,omitempty"`
}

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

// TerzoObjectStoreSpec configures a shared cloud or POSIX object_store
// (s3://, gs://, az://, file://) for Tier-2 Parquet segments and versioned
// Tier-1 catalog snapshots shared between the primary and stateless read replicas.
type TerzoObjectStoreSpec struct {
	// URL is the object_store URI (e.g. s3://bucket/prefix, gs://bucket/prefix,
	// az://container/prefix, or file:///mnt/shared).
	// +kubebuilder:validation:MinLength=1
	URL string `json:"url"`

	// Endpoint overrides the S3-compatible endpoint (e.g. http://minio:9000).
	// +optional
	Endpoint string `json:"endpoint,omitempty"`

	// Region sets the cloud region (e.g. us-east-1).
	// +optional
	Region string `json:"region,omitempty"`

	// CredentialsSecretName references a Secret containing cloud credentials
	// (e.g. AWS_ACCESS_KEY_ID, AWS_SECRET_ACCESS_KEY) injected via envFrom.
	// +optional
	CredentialsSecretName string `json:"credentialsSecretName,omitempty"`

	// AllowHTTP permits plain HTTP connections (for in-cluster MinIO / development).
	// +optional
	AllowHTTP bool `json:"allowHTTP,omitempty"`

	// ReplicaSyncMs sets the catalog polling interval in milliseconds on read replicas.
	// +kubebuilder:validation:Minimum=0
	// +optional
	ReplicaSyncMs *int64 `json:"replicaSyncMs,omitempty"`
}

// TerzoWitnessSpec configures an optional lightweight Raft-only voting tie-breaker
// Pod (no database data, no Flight SQL) for cost-optimized 2-Data + 1-Witness clusters.
type TerzoWitnessSpec struct {
	// Enabled deploys a 1-replica Raft witness StatefulSet alongside the data StatefulSet.
	Enabled bool `json:"enabled"`

	// Resources declares CPU and memory requests and limits for the witness Pod.
	// +optional
	Resources corev1.ResourceRequirements `json:"resources,omitempty"`
}

// TerzoHighAvailabilitySpec configures shared-nothing Raft-coordinated streaming
// WAL High Availability with automatic failover and zero runtime object-store dependency.
type TerzoHighAvailabilitySpec struct {
	// Enabled turns on embedded Raft control plane + gRPC streaming WAL replication.
	// +kubebuilder:default:=false
	Enabled bool `json:"enabled"`

	// Replicas is the number of voting Data Pods in the HA StatefulSet
	// (3 for standard 3-data-node HA, or 2 when witness.enabled=true).
	// +kubebuilder:validation:Minimum=2
	// +kubebuilder:validation:Maximum=7
	// +kubebuilder:default:=3
	Replicas int32 `json:"replicas,omitempty"`

	// Witness configures an optional lightweight Raft tie-breaker Pod.
	// +optional
	Witness *TerzoWitnessSpec `json:"witness,omitempty"`

	// SyncMode selects streaming WAL replication durability: sync (default, RPO=0),
	// quorum, or async.
	// +kubebuilder:validation:Enum=sync;quorum;async
	// +kubebuilder:default:=sync
	SyncMode string `json:"syncMode,omitempty"`

	// MinSyncStandbys is the minimum number of standby WAL ACKs required in sync mode.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:default:=1
	MinSyncStandbys int32 `json:"minSyncStandbys,omitempty"`

	// SynchronousCommit sets the standby ACK level: flush (default: WAL fsync ACK)
	// or apply (after local redb apply).
	// +kubebuilder:validation:Enum=flush;apply
	// +kubebuilder:default:=flush
	SynchronousCommit string `json:"synchronousCommit,omitempty"`

	// SyncPolicy controls primary write behavior when sync standbys are unreachable:
	// strict (default, RPO=0) or best-effort (opt-in for 2-Data + 1-Witness).
	// +kubebuilder:validation:Enum=strict;best-effort
	// +kubebuilder:default:=strict
	SyncPolicy string `json:"syncPolicy,omitempty"`

	// DegradeToAsyncAfterMs is the grace window in milliseconds before best-effort
	// syncPolicy temporarily degrades to async while Raft quorum remains healthy.
	// +kubebuilder:validation:Minimum=500
	// +kubebuilder:default:=30000
	DegradeToAsyncAfterMs int64 `json:"degradeToAsyncAfterMs,omitempty"`

	// GroupCommitMs sets the WAL group-commit coalescing window in milliseconds (default 5).
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:default:=5
	GroupCommitMs *int64 `json:"groupCommitMs,omitempty"`

	// HAPort is the internal multiplexed Raft + WAL streaming gRPC port.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=65535
	// +kubebuilder:default:=50052
	HAPort int32 `json:"haPort,omitempty"`

	// ProbePort is the internal HTTP health/readiness/role/metrics/switchover port.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=65535
	// +kubebuilder:default:=9090
	ProbePort int32 `json:"probePort,omitempty"`

	// TLSSecretName references an optional Secret containing tls.crt, tls.key, and
	// ca.crt for mutual TLS (mTLS) encryption of internal HA gRPC traffic.
	// +optional
	TLSSecretName string `json:"tlsSecretName,omitempty"`

	// AntiAffinity controls pod spreading across availability zones and nodes:
	// soft (default, preferred), hard (required per node), or none.
	// +kubebuilder:validation:Enum=soft;hard;none
	// +kubebuilder:default:=soft
	AntiAffinity string `json:"antiAffinity,omitempty"`
}

// TerzoWorkersSpec configures an elastic pool of stateless Arrow Flight SQL
// worker Pods for Distributed Arrays (`darray`/`dfarray`) discovered via headless DNS.
type TerzoWorkersSpec struct {
	// Replicas is the number of stateless worker Pods (0 disables the worker pool).
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:default:=0
	Replicas int32 `json:"replicas,omitempty"`

	// Resources declares optional CPU and memory requests/limits for worker Pods.
	// +optional
	Resources corev1.ResourceRequirements `json:"resources,omitempty"`
}

// TerzoBackupArchiveSpec configures optional off-cluster Disaster Recovery (DR)
// base backups and continuous PITR WAL archiving executed from HA Standbys
// (zero Primary write I/O impact; HA-D1 / UC-PITR).
type TerzoBackupArchiveSpec struct {
	// ArchiveStore configures the off-cluster object store (s3://, gs://, az://, file://)
	// holding MVCC DR base backups, deduplicated Tier-2 Parquet segments, and continuous WAL archives.
	ArchiveStore *TerzoObjectStoreSpec `json:"archiveStore"`

	// ArchiveIntervalMs controls how frequently Standbys archive new WAL frames in ms (default: 5000).
	// +kubebuilder:validation:Minimum=50
	// +optional
	ArchiveIntervalMs *int64 `json:"archiveIntervalMs,omitempty"`

	// BaseBackupIntervalSecs controls periodic MVCC DR base backups in seconds (default: 86400; 0 = initial + on-demand).
	// +kubebuilder:validation:Minimum=0
	// +optional
	BaseBackupIntervalSecs *int64 `json:"baseBackupIntervalSecs,omitempty"`

	// RetentionBackups limits retained DR base backups per database (default: 7; 0 = keep all).
	// +kubebuilder:validation:Minimum=0
	// +optional
	RetentionBackups *int32 `json:"retentionBackups,omitempty"`

	// StandbyOnly restricts DR archiving strictly to HA Standbys (default: true).
	// +optional
	StandbyOnly *bool `json:"standbyOnly,omitempty"`
}

// TerzoArchiveStatus surfaces live DR WAL archiving & PITR recoverable-window posture (PITR-2).
type TerzoArchiveStatus struct {
	// Enabled is true when continuous off-cluster WAL archiving is configured on this instance.
	Enabled bool `json:"enabled"`

	// ArchivedLSN reports the highest WAL LSN confirmed archived off-cluster.
	ArchivedLSN int64 `json:"archivedLsn,omitempty"`

	// LastBaseBackupID reports the latest verified off-cluster MVCC DR base backup identifier.
	LastBaseBackupID string `json:"lastBaseBackupId,omitempty"`

	// EarliestRecoverableTime reports the earliest PITR timestamp (RFC 3339) in the archive window.
	EarliestRecoverableTime string `json:"earliestRecoverableTime,omitempty"`

	// LatestRecoverableTime reports the latest PITR timestamp (RFC 3339) in the archive window.
	LatestRecoverableTime string `json:"latestRecoverableTime,omitempty"`
}

// TerzoStudioLLMSpec configures the optional server-side AI query builder and
// plan analyzer inside Terzo Studio. Provider API keys live strictly in the
// referenced Secret and are never exposed to browser clients.
type TerzoStudioLLMSpec struct {
	// Provider selects the AI backend: offline (default deterministic mode),
	// gemini, openai, anthropic, ollama, or openai-compatible.
	// +kubebuilder:validation:Enum=offline;gemini;openai;anthropic;ollama;openai-compatible
	// +kubebuilder:default:=offline
	// +optional
	Provider string `json:"provider,omitempty"`

	// Model overrides the default model identifier for the chosen provider.
	// +optional
	Model string `json:"model,omitempty"`

	// Endpoint overrides the LLM API base URL (e.g. an in-cluster Ollama or vLLM Service).
	// +optional
	Endpoint string `json:"endpoint,omitempty"`

	// CredentialsSecretName references a Secret containing provider API key env vars
	// (e.g. TERZO_LLM_API_KEY, GEMINI_API_KEY, OPENAI_API_KEY, ANTHROPIC_API_KEY)
	// injected server-side via envFrom.
	// +optional
	CredentialsSecretName string `json:"credentialsSecretName,omitempty"`
}

// TerzoStudioSpec configures the optional standalone Terzo Studio browser UI
// Deployment (<name>-studio) and Service (<name>-studio) speaking Arrow Flight SQL.
type TerzoStudioSpec struct {
	// Enabled deploys the Terzo Studio Deployment and Service when true, or
	// cleanly removes owned Studio resources when false.
	// +kubebuilder:default:=false
	Enabled bool `json:"enabled"`

	// Image is a Terzo Studio container image built from Dockerfile.studio.
	// Required when enabled is true. Pin a digest for production.
	// +optional
	Image string `json:"image,omitempty"`

	// Port is the HTTP port served by terzo-studio.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=65535
	// +kubebuilder:default:=8080
	// +optional
	Port int32 `json:"port,omitempty"`

	// Service configures the Studio Kubernetes Service (ClusterIP default).
	// +optional
	Service TerzoServiceSpec `json:"service,omitempty"`

	// TargetEndpoint selects which Arrow Flight SQL endpoint Studio connects to:
	// auto (default: <name>-ro read endpoint when readReplicas > 0 or HA enabled,
	// else primary <name>), primary, or replica.
	// +kubebuilder:validation:Enum=auto;primary;replica
	// +kubebuilder:default:=auto
	// +optional
	TargetEndpoint string `json:"targetEndpoint,omitempty"`

	// ReadOnly enforces the BFF read-only mutation gate when true (default: true).
	// +optional
	ReadOnly *bool `json:"readOnly,omitempty"`

	// MaxRows configures the browser row-cap guardrail per query (0 = unlimited).
	// +kubebuilder:validation:Minimum=0
	// +optional
	MaxRows *int32 `json:"maxRows,omitempty"`

	// LLM configures optional server-side AI query assistance.
	// +optional
	LLM *TerzoStudioLLMSpec `json:"llm,omitempty"`

	// Resources declares optional CPU and memory requests/limits for Studio Pods.
	// +optional
	Resources corev1.ResourceRequirements `json:"resources,omitempty"`
}

// TerzoStreamingSpec configures optional real-time spatio-temporal streaming
// memory budgets and Tier-1 -> Tier-2 rolling 4D compaction cadence passed to
// Terzo server Pods (`--stream-tier0-max-mb`, `--stream-compact-interval`).
type TerzoStreamingSpec struct {
	// Tier0MaxMB configures the soft Tier-0 in-memory frontline/assembler RAM
	// budget in MiB (`--stream-tier0-max-mb`). 0 leaves Tier 0 unbounded.
	// +kubebuilder:validation:Minimum=0
	// +optional
	Tier0MaxMB *int32 `json:"tier0MaxMB,omitempty"`

	// CompactInterval configures the background Tier-1 -> Tier-2 rolling 4D
	// Parquet compaction sweep interval (`--stream-compact-interval`), expressed
	// as a duration ("5s", "500ms", "1m") or positive integer milliseconds ("5000").
	// +kubebuilder:validation:Pattern=`^[0-9]+(ms|s|m|h)?$`
	// +optional
	CompactInterval string `json:"compactInterval,omitempty"`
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

	// ReadReplicas is the number of stateless read-only Arrow Flight SQL replica
	// Pods serving queries from the shared objectStore (requires spec.objectStore).
	// +kubebuilder:validation:Minimum=0
	// +optional
	ReadReplicas *int32 `json:"readReplicas,omitempty"`

	// ObjectStore configures shared Tier-2 Parquet storage and catalog snapshot
	// publishing (s3://, gs://, az://, file://) for stateless read replicas.
	// +optional
	ObjectStore *TerzoObjectStoreSpec `json:"objectStore,omitempty"`

	// UsersSecretName references a Secret containing a users.txt key generated
	// with `terzo --passwd`. When omitted, Terzo serves without authentication.
	// +optional
	UsersSecretName string `json:"usersSecretName,omitempty"`

	// TLSSecretName references a TLS Secret containing tls.crt and tls.key.
	// When set, Arrow Flight SQL is served with TLS.
	// +optional
	TLSSecretName string `json:"tlsSecretName,omitempty"`

	// HighAvailability configures shared-nothing Raft-coordinated streaming WAL
	// High Availability (3-Data or 2-Data + 1-Witness) with automatic failover.
	// +optional
	HighAvailability *TerzoHighAvailabilitySpec `json:"highAvailability,omitempty"`

	// Workers configures an optional elastic pool of stateless Arrow Flight SQL
	// worker Pods discovered automatically via headless DNS (`--workers-dns`).
	// +optional
	Workers *TerzoWorkersSpec `json:"workers,omitempty"`

	// Backup configures optional Standby-side off-cluster DR base backups and
	// continuous PITR WAL archiving to an external object store (UC-PITR).
	// +optional
	Backup *TerzoBackupArchiveSpec `json:"backup,omitempty"`

	// Studio configures an optional standalone Terzo Studio browser workbench
	// Deployment and Service connecting over Arrow Flight SQL.
	// +optional
	Studio *TerzoStudioSpec `json:"studio,omitempty"`

	// Streaming configures optional real-time spatio-temporal streaming resource
	// budgets and rolling compaction flags passed to Terzo server Pods.
	// +optional
	Streaming *TerzoStreamingSpec `json:"streaming,omitempty"`

	// MaintenanceWindow declares an optional time-zone-aware maintenance window
	// deferring non-emergency disruptive rollouts and coordinating with scheduled
	// backups (UC-MWM).
	// +optional
	MaintenanceWindow *TerzoMaintenanceWindowSpec `json:"maintenanceWindow,omitempty"`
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

	// ReadyReplicas is the number of ready primary Terzo Pods.
	ReadyReplicas int32 `json:"readyReplicas,omitempty"`

	// ReadyReadReplicas is the number of ready stateless read-replica Pods.
	ReadyReadReplicas int32 `json:"readyReadReplicas,omitempty"`

	// ServiceName is the client-facing Kubernetes Service.
	ServiceName string `json:"serviceName,omitempty"`

	// FlightEndpoint is the in-cluster Arrow Flight SQL primary endpoint.
	FlightEndpoint string `json:"flightEndpoint,omitempty"`

	// ReadEndpoint is the in-cluster Arrow Flight SQL read-replica endpoint
	// (<name>-ro.<namespace>.svc:<flightPort>) when spec.readReplicas > 0.
	ReadEndpoint string `json:"readEndpoint,omitempty"`

	// EffectiveImage reports the converged StatefulSet workload image (or the
	// initial requested image before first readiness).
	EffectiveImage string `json:"effectiveImage,omitempty"`

	// PrimaryPod reports the currently elected HA primary Pod name when
	// spec.highAvailability.enabled is true.
	PrimaryPod string `json:"primaryPod,omitempty"`

	// Epoch reports the current monotonic HA fencing epoch observed from the cluster.
	Epoch int64 `json:"epoch,omitempty"`

	// StandbyPods lists the ready HA standby Pod names.
	StandbyPods []string `json:"standbyPods,omitempty"`

	// SyncDegraded reports true when best-effort sync policy is temporarily degraded to async.
	SyncDegraded bool `json:"syncDegraded,omitempty"`

	// ReadyWorkers is the number of ready stateless distributed worker Pods.
	ReadyWorkers int32 `json:"readyWorkers,omitempty"`

	// Archive surfaces live off-cluster DR WAL archiving and PITR recoverable-window state (UC-PITR).
	// +optional
	Archive *TerzoArchiveStatus `json:"archive,omitempty"`

	// StudioEndpoint is the in-cluster HTTP URL of Terzo Studio when spec.studio.enabled is true.
	StudioEndpoint string `json:"studioEndpoint,omitempty"`

	// StudioReady reports true when the owned Terzo Studio Deployment has at least one ready Pod.
	StudioReady bool `json:"studioReady,omitempty"`

	// MaintenanceWindow surfaces the live maintenance-window evaluation, deferred
	// operations, and audited security/emergency overrides (UC-MWM).
	// +optional
	MaintenanceWindow *TerzoMaintenanceWindowStatus `json:"maintenanceWindow,omitempty"`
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
