# Architecture

Three controllers reconcile three namespaced custom resource kinds in the
`database.terzo.io/v1alpha1` group:

1. `TerzoReconciler` reconciles a `Terzo` instance, which owns a client Service,
   a headless Service, and a StatefulSet (`replicas=1` when active, or
   `replicas=0` with `Phase=Suspended` when `spec.suspended=true`). The
   StatefulSet owns its PVC (`data-<name>-0`) through `volumeClaimTemplates` and
   retains it across scale-down (`whenScaled: Retain`).
2. `TerzoBackupReconciler` reconciles a `TerzoBackup`, validating that the
   target `Terzo` instance exists and creating an owned restricted `batch/v1`
   Job (`terzobackup-<name>`) that mounts `data-<instanceName>-0` read-only at
   `/var/lib/terzo` and `spec.storageClaimName` at `/backup`, archiving database
   state to `/backup/<backupName>.tar.gz`. `TerzoBackupReconciler` attaches
   finalizer `database.terzo.io/backup-cleanup` to all non-deleting
   `TerzoBackup` resources (both `Retain` and `Delete` policies), blocks
   deletion with `Reason=BackupInUseByRestore` if any `TerzoRestore` referencing
   the backup is active (`Pending` or `Running`), and once unblocked either
   releases the finalizer immediately (`Retain`) or runs owned cleanup Job
   `terzobackup-cleanup-<name>` (`rm -f /backup/<name>.tar.gz`, mounting only
   `/backup` and `/tmp` and never `data-<instanceName>-0`) to completion before
   releasing the finalizer (`Delete`). If the cleanup Job fails, the controller
   sets `Phase=Failed (Reason=JobFailed)` and requeues after
   `requeuePrerequisiteDelay` (recoverable by deleting the failed cleanup Job or
   patching `spec.deletionPolicy: Retain`).
3. `TerzoRestoreReconciler` reconciles a `TerzoRestore`, checking for an
   existing owned restore Job before validating prerequisites (so an in-flight
   restore Job converges cleanly even if its source backup later begins
   terminating), rejecting terminating `TerzoBackup` resources
   (`!backup.DeletionTimestamp.IsZero()`) when creating a new restore Job, and
   creating an owned restricted `batch/v1` Job (`terzorestore-<name>`) that
   extracts `/backup/<backupName>.tar.gz` onto `data-<instanceName>-0` at
   `/var/lib/terzo`.

Reconciliation is level-driven and uses deterministic child names, owner
references, Principle 11 contract doc-blocks (`Pre-conditions:`,
`Post-conditions:`, `Invariants:`, `Reconcile-trigger conditions:`), named
requeue duration constants (`requeuePrerequisiteDelay`, `requeueWorkloadDelay`,
`requeueProgressDelay`), `// IRREVERSIBLE:` + CEL `XValidation` immutability on
storage and backup/restore target fields, transition-only Kubernetes Events, and
conflict-safe status updates (`retry.RetryOnConflict`).
`TerzoReconciler` uses server-side apply under the `terzo-operator` field
manager and watches the CR, owned Services/StatefulSets, and Secrets referenced
by a CR. Missing Secret, instance, or backup prerequisites produce a
`Degraded`/`Failed` status with reason `PrerequisiteMissing` and a bounded
requeue; they do not create a predictably failing workload or Job.

No finalizer is used on `Terzo` or `TerzoRestore` because every managed
resource is inside Kubernetes and carries an owner reference; `TerzoBackup`
attaches `database.terzo.io/backup-cleanup` to all non-deleting backups so
active-restore dependency checks (`DBK-2`) and optional on-PVC archive deletion
(`DeletionPolicy=Delete`) complete before CR removal. PVC retention semantics on instance deletion
are explicitly controlled via `spec.storage.retentionPolicy` (`Retain` by
default, or `Delete` when configured), which maps to the StatefulSet
`persistentVolumeClaimRetentionPolicy.whenDeleted` setting (`whenScaled` is
always `Retain`).

The Terzo runtime binds `--server` to `127.0.0.1:<secondoPort>` because the
SECONDO protocol is unencrypted, and binds `--flight` to
`0.0.0.0:<flightPort>` when both `usersSecretName` and `tlsSecretName` are
configured (or `127.0.0.1:<flightPort>` otherwise). When `usersSecretName` or
`tlsSecretName` is set, after validating non-empty required keys (`users.txt`,
`tls.crt`, `tls.key`), `TerzoReconciler` computes a deterministic metadata-only
SHA-256 hex digest over the referenced `Secret` metadata (`Name`, `UID`,
`ResourceVersion`) without hashing `Secret` data bytes and writes it to the Pod
template annotation `database.terzo.io/secret-hash` so in-place Secret rotations
trigger an automatic StatefulSet rollout.

The readiness chain is:

1. API validation accepts the CR.
2. Referenced Secret required keys are non-empty (and the metadata-only SHA-256
   digest over `Name`, `UID`, and `ResourceVersion` is recorded on
   `database.terzo.io/secret-hash` when configured).
3. Desired Kubernetes resources apply successfully.
4. `isStatefulSetReady` verifies that `Containers[0].Image == desiredImage`,
   `observedGeneration >= generation`, `readyReplicas == 1`,
   `currentReplicas == 1`, and `updateRevision` is either empty or equal to
   `currentRevision` so rolling upgrades and rollbacks report
   `Phase=Progressing` with `status.effectiveImage` preserved on the active
   image until converged.
5. Status publishes `Available=True`, `effectiveImage`, and in-cluster endpoints.
6. End-to-end (`make test-e2e`) and sandbox (`make tryout-test`) suites verify
   semantic database readiness by executing a real Terzo query against the
   provisioned instance, round-trip backup and restore via `TerzoBackup` and
   `TerzoRestore`, and stateful in-place upgrade and rollback preserving
   database state.
