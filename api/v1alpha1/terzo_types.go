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
