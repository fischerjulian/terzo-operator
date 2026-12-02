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

The Terzo runtime serves Arrow Flight SQL exclusively (`--flight`, binding to
`0.0.0.0:<flightPort>` when both `usersSecretName` and `tlsSecretName` are
configured, or `127.0.0.1:<flightPort>` otherwise). The legacy unencrypted
SECONDO wire protocol (`--server`, `secondoPort`, `secondoEndpoint`) has been
removed (`T-0003`). When `spec.objectStore` is configured, the primary passes
`--role primary --object-store <url> --cache-dir /tmp/terzo-cache`, and when
`spec.readReplicas > 0`, the controller reconciles a stateless read-replica
`Deployment` (`<name>-ro`, `--role replica`) and read-only `Service` (`<name>-ro`).
When `usersSecretName`, `tlsSecretName`, `objectStore.credentialsSecretName`,
or `studio.llm.credentialsSecretName` is set, after validating non-empty
required keys (`users.txt`, `tls.crt`, `tls.key`, and at least one non-empty
LLM credential key), `TerzoReconciler` computes a deterministic metadata-only
SHA-256 hex digest over the referenced `Secret` metadata (`Name`, `UID`,
`ResourceVersion`) without hashing `Secret` data bytes and writes it to the Pod
template annotation `database.terzo.io/secret-hash` so in-place Secret
rotations trigger an automatic rollout.

When `spec.studio.enabled` is true, `TerzoReconciler` reconciles an owned
restricted non-root `Deployment` (`<name>-studio`) and `Service`
(`<name>-studio`) running the standalone `terzo-studio` browser workbench and
AI BFF against the cluster's Arrow Flight SQL endpoint (`<name>-ro` by default
when read replicas or HA are enabled, otherwise primary `<name>`). When
`spec.tlsSecretName` is set, only the public `tls.crt` key is projected into
`<name>-studio` for `--tls-ca` verification; neither `tls.key` nor `users.txt`
is ever mounted into Studio Pods. Suspending the `Terzo` CR scales
`<name>-studio` to `0`, and disabling `spec.studio` cleanly deletes the owned
Studio Deployment and Service.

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

## Lifecycle policy defaults (DS-24)

Disposition of the eight maintainer-set defaults in
`.datasmithos/reference-model/lifecycle-policy-defaults.md` for `terzo-operator`
(`v0.7.0-rc.1`, `v1alpha1`), with `po`/maintainer design-gate waivers `DL-001`..`DL-004`
ratified in [docs/decision-log.md](decision-log.md),
[handoffs/slice-21__po-to-devctl.yaml](../handoffs/slice-21__po-to-devctl.yaml), and
[handoffs/slice-22__po-to-devctl.yaml](../handoffs/slice-22__po-to-devctl.yaml):

| Entry | Canon default | `terzo-operator` `v1alpha1` realization and disposition |
| --- | --- | --- |
| 1. Deletion protection | Protection exists; off by default (`operator-overridable`, `record on instance: yes`) | **Approved `v1alpha1` waiver (`DL-001` in `docs/decision-log.md`, `handoffs/slice-21__po-to-devctl.yaml`, and `handoffs/slice-22__po-to-devctl.yaml`).** Instance deletion is off/unguarded by default (`Terzo` and `TerzoRestore` carry no deletion-blocking finalizer and rely on Kubernetes `ownerReferences` garbage collection; `TerzoBackup` attaches `database.terzo.io/backup-cleanup` strictly to guard active restores under `DBK-2` and optional `DeletionPolicy=Delete` archive cleanup). Because `api/v1alpha1` does not expose an operator-overridable `deletionProtection` spec/status field on `Terzo`, that field is waived in `v1alpha1` (`DL-001`) and deferred to `v1beta1`. |
| 2. Data on instance deletion | `Delete` by default, consumer-overridable to `Retain` or back at any time (`record on instance: yes`) | **Approved `v1alpha1` waiver (`DL-002` in `docs/decision-log.md`, `handoffs/slice-21__po-to-devctl.yaml`, and `handoffs/slice-22__po-to-devctl.yaml`).** To prevent accidental data loss in `development`-class clusters where automated scheduled backups (`UC-SBK`) are deferred, `Terzo.spec.storage.retentionPolicy` and `TerzoBackup.spec.deletionPolicy` default to `Retain` while supporting consumer-overridable `Delete` opt-in recorded on the CR spec (`persistentVolumeClaimRetentionPolicy.whenDeleted: Delete` and cleanup Job `terzobackup-cleanup-<name>`). In addition, `Terzo.spec.storage` is immutable after creation (`// IRREVERSIBLE:` + CEL `XValidation`) in `v1alpha1` due to Kubernetes StatefulSet `volumeClaimTemplates` constraints (`DL-002`), while `TerzoBackup.spec.deletionPolicy` remains mutable at any time. |
| 3. Retained data and a new same-name instance | Refuse visibly unless the user declares adoption on the new instance (`fixed; explicit adoption is permitted input`) | **Approved `v1alpha1` waiver (`DL-003` in `docs/decision-log.md`, `handoffs/slice-21__po-to-devctl.yaml`, and `handoffs/slice-22__po-to-devctl.yaml`).** On backup/restore surfaces, `TerzoBackupReconciler` enforces the `DBK-2` active-restore guard (`Degraded=True`, `Reason=BackupInUseByRestore`, transition-only Warning event `BackupInUseByRestore`) whenever any referencing `TerzoRestore` is non-terminal (`Pending` or `Running`), and `TerzoRestoreReconciler` rejects newly created restores targeting a terminating backup. For `Terzo` instances, Kubernetes StatefulSet `volumeClaimTemplates` automatically re-bind a retained `data-<name>-0` PVC when a new same-name `Terzo` CR is created without an explicit adoption field on `Terzo.spec.storage`; an explicit pre-existing PVC refusal gate and `adoptExistingPVC` field are waived in `v1alpha1` (`DL-003`) and deferred to `v1beta1`. |
| 4. Bindings of a deleted instance | Cascade after verified revocation (`fixed`) | **Deferred (`not-applicable` in `v0.6.6`, `UC-CSB`/`UC-DSB` deferred).** Dedicated `ServiceBinding` resources (`UC-CSB`, `UC-DSB`) are deferred in `v0.6.6`; authentication and TLS material are supplied via externally managed `usersSecretName` and `tlsSecretName` `Secret`s. |
| 5. Grant and revocation bounds | Three minutes each (`operator-overridable`, `record on instance: yes`) | **Deferred (`not-applicable` in `v0.6.6`, `UC-CSB`/`UC-DSB` deferred).** Deferred alongside `UC-CSB` and `UC-DSB`. Rotation of `usersSecretName` or `tlsSecretName` triggers an immediate StatefulSet rollout via `database.terzo.io/secret-hash`. |
| 6. Binding credential scope | Least privilege; administrative commands excluded by default (`operator-overridable`, `record on instance: yes`) | **Deferred (`not-applicable` in `v0.6.6`, `UC-CSB`/`UC-DSB` deferred).** Deferred alongside `UC-CSB` and `UC-DSB`; user credentials in `usersSecretName` (`users.txt`) are provisioned externally by the operator/user. |
| 7. Transport in binding credentials | Explicit machine-readable transport/TLS declaration (`fixed`) | **Adopted for instance endpoints (`grpc://`, `grpc+tls://` in `Terzo.status`); per-binding Secret payloads deferred with `UC-CSB`.** `Terzo.status.flightEndpoint` (and `Terzo.status.readEndpoint` when `spec.readReplicas > 0`) publish explicit Arrow Flight SQL URI schemes (`grpc://<name>.<ns>.svc:<flightPort>` when unencrypted, `grpc+tls://<name>.<ns>.svc:<flightPort>` when `spec.tlsSecretName` is configured), so clients never guess transport or TLS posture from port numbers alone; per-binding Secret credential payloads are deferred alongside `UC-CSB`. |
| 8. Stuck cleanup warning | Ten minutes after deletion begins; warn and continue retrying; never drop finalizers early (`operator-overridable`, `record on instance: yes`) | **Approved `v1alpha1` waiver (`DL-004` in `docs/decision-log.md`, `handoffs/slice-21__po-to-devctl.yaml`, and `handoffs/slice-22__po-to-devctl.yaml`).** `TerzoBackup` mounts `data-<instanceName>-0` read-only (`ReadOnly: true`), `TerzoRestore` requires an explicit CR, and `terzobackup-cleanup-<name>` mounts only `/backup` and `/tmp` (never `data-<instanceName>-0`). When backup deletion is blocked by an active restore (`BackupInUseByRestore`) or a failed cleanup Job (`BackupCleanupFailed`, `Phase=Failed`, `Reason=JobFailed`), the controller immediately emits a transition-only Warning event and requeues (`requeuePrerequisiteDelay`) without ever dropping `database.terzo.io/backup-cleanup` because time elapsed; an operator-overridable 10-minute threshold timer recorded on the instance is waived in `v1alpha1` (`DL-004`) and deferred to `v1beta1`. |
