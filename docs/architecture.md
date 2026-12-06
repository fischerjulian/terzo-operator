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

Disposition of all eight maintainer-set defaults in
`.datasmithos/reference-model/lifecycle-policy-defaults.md` for `terzo-operator`
(`v1alpha1`, DataSmithOS `v0.123.0`). Historical `v0.6.x` waivers `DL-001`..`DL-004`
were **resolved and closed in `slice-31`** (`2026-12-06`; see
[docs/decision-log.md](decision-log.md)):

| Entry | Canon default | `terzo-operator` `v1alpha1` realization and disposition |
| --- | --- | --- |
| 1. Deletion protection | Protection exists; off by default (`operator-overridable`, `record on instance: yes`) | **Implemented (`slice-31`, `DL-001` resolved).** `Terzo.spec.deletionProtection` defaults to `false` (recorded in `status.deletionProtection`). When `true`, `TerzoReconciler` attaches `database.terzo.io/deletion-protection` and blocks deletion with `Degraded=True (Reason=DeletionProtected)` until explicitly set back to `false` (`internal/controller/lifecycle_policy.go`, proven live in `make test-e2e-dr`). |
| 2. Data on instance deletion | `Delete` by default, consumer-overridable to `Retain` or back at any time (`record on instance: yes`) | **Implemented (`slice-31`, `DL-002` resolved).** `Terzo.spec.storage.retentionPolicy` (`Retain` safe default) and `TerzoBackup.spec.deletionPolicy` are consumer-overridable (`Retain <-> Delete`) at any time while `storage.size` and `storage.storageClassName` remain immutable via CEL `XValidation`, with the effective policy recorded in `Terzo.status.effectiveRetentionPolicy` (proven live against kube-apiserver in `make test-e2e-dr`). |
| 3. Retained data and a new same-name instance | Refuse visibly unless the user declares adoption on the new instance (`fixed; explicit adoption is permitted input`) | **Implemented (`slice-31`, `DL-003` resolved).** `checkRetainedPVCGuard` inspects for a pre-existing retained `data-<name>-0` PVC before creating a new StatefulSet and visibly refuses (`Phase=Degraded`, `Reason=RetainedPVCExists`) unless `spec.storage.adoptExistingPVC: true` is declared (`internal/controller/lifecycle_policy.go`, proven live with Flight SQL sentinel preservation in `make test-e2e-dr`). `TerzoBackup` additionally enforces the `DBK-2` active-restore guard (`Reason=BackupInUseByRestore`). |
| 4. Bindings of a deleted instance | Cascade after verified revocation (`fixed`) | **Implemented (`slice-28`, `UC-CSB`/`UC-DSB`).** `TerzoBindingReconciler` removes principals from `<instance>-managed-users`, bumps `database.terzo.io/users-sync-hash` for zero-restart reload, verifies rejected Arrow Flight SQL TLS Handshake (`DSB-6`, `Revoked=True`), deletes the consumer Secret, and releases `database.terzo.io/binding-cleanup` (`make test-e2e-binding`). |
| 5. Grant and revocation bounds | Three minutes each (`operator-overridable`, `record on instance: yes`) | **Implemented (`slice-28`).** Live grant verification and zero-restart revocation (`binding_verifier.go` + instant per-user session eviction in `terzo`) complete within seconds and are proven live in `make test-e2e-binding`. |
| 6. Binding credential scope | Least privilege; administrative commands excluded by default (`operator-overridable`, `record on instance: yes`) | **Implemented (`slice-28`).** `TerzoBinding` enforces least-privilege roles (`read-only`, `read-write`, `database-admin`) and explicitly rejects `files`, `all`, and wildcard `database-admin` (`make test-e2e-binding`). |
| 7. Transport in binding credentials | Explicit machine-readable transport/TLS declaration (`fixed`) | **Implemented (`slice-28`).** Both `Terzo.status.flightEndpoint` / `readEndpoint` and `TerzoBinding` `servicebinding.io` Secrets publish explicit `grpc://` or `grpc+tls://` URIs alongside `ca.crt`. |
| 8. Stuck cleanup warning | Ten minutes after deletion begins; warn and continue retrying; never drop finalizers early (`operator-overridable`, `record on instance: yes`) | **Implemented (`slice-31`, `DL-004` resolved).** Both `Terzo` and `TerzoBackup` expose `spec.stuckCleanupWarningSeconds` (default `600` = 10 minutes), record `status.effectiveStuckCleanupWarningSeconds`, and publish `CleanupStuck=True` plus a transition-only `CleanupStuck` Warning event once elapsed deletion time meets or exceeds the threshold while continuing retries without ever dropping finalizers early (`internal/controller/lifecycle_policy.go`, `dr_ds24_unit_test.go`, `make test-e2e-dr`). |
