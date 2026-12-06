# terzo-operator

`terzo-operator` is a Kubernetes operator for running one durable
[Terzo](https://github.com/fischerjulian/terzo) spatio-temporal database server
per `Terzo` custom resource, with declarative PVC-backed backup and restore via
`TerzoBackup` and `TerzoRestore`. It is built with Operator SDK and Go and
follows the DataSmithOS operator stack pinned at `v0.124.0`.

The current `v1alpha1` scope (`v0.7.0-rc.1`) creates:

- a single-replica StatefulSet with a persistent volume and configurable PVC
  retention policy (`Retain` default, `Delete` optional);
- deliberate Stop/Start service instance lifecycle (`UC-SSI`, `spec.suspended`)
  that scales the StatefulSet to zero replicas while retaining `data-<name>-0`
  (`Phase=Suspended`, `Reason=InstanceSuspended`) and resumes back to `Ready`;
- an internal headless Service and a client-facing Service;
- Arrow Flight SQL endpoint (`flightEndpoint`) and optional stateless read-replica endpoint (`readEndpoint`, `<name>-ro`);
- optional user authentication and Flight SQL TLS from existing Secrets, with
  automatic StatefulSet rollout on Secret rotation via a deterministic
  metadata-only SHA-256 `database.terzo.io/secret-hash` Pod template annotation
  over `Secret` metadata (`Name`, `UID`, `ResourceVersion`) without hashing
  `Secret` data bytes;
- in-place operand upgrade and rollback with cache-safe revision-aware
  StatefulSet readiness (`Containers[0].Image == desiredImage` and
  `currentRevision == updateRevision`) and `status.effectiveImage` preserved on
  the active image while `Progressing`;
- restricted `batch/v1` Jobs for archiving (`TerzoBackup`), safe backup deletion
  with active-restore dependency guard under both `Retain` and `Delete` policies
  (`UC-DBK`, `spec.deletionPolicy: Retain|Delete`, finalizer
  `database.terzo.io/backup-cleanup`, `Reason=BackupInUseByRestore`, and
  PVC-isolated cleanup Job `terzobackup-cleanup-<name>` mounting only `/backup`
  and `/tmp`), and recovering (`TerzoRestore`, rejecting terminating backups
  while allowing already-running restore Jobs to finish) database state on
  persistent volumes;
- progress, availability, suspended, and degraded conditions with transition-only
  Kubernetes Events.

The current `v1alpha1` release (`v0.9.0-rc.1`, Slices 31–33) covers all **21
applicable DataSmithOS `v0.124.0` standard use cases**: single-instance
lifecycle with all eight `DS-24` lifecycle policy defaults implemented
(`spec.deletionProtection`, mutable `spec.storage.retentionPolicy`,
`RetainedPVCExists` refusal & `spec.storage.adoptExistingPVC`, and
`CleanupStuck` warning thresholds), first-class Service Binding (`TerzoBinding`,
`UC-CSB` & `UC-DSB`, `make test-e2e-binding`, 6/6 live `service-round-trip`),
recurring Scheduled Backups (`TerzoBackupSchedule`, `UC-SBK`,
`make test-e2e-scheduled-backup`), declarative Maintenance Window Management
(`spec.maintenanceWindow`, `UC-MWM`, `make test-e2e-maintenance`), declarative
Disaster Recovery (`spec.disasterRecovery`, `UC-DR` `DR-1`..`DR-9` with
non-disruptive rehearsal & suspended cutover Jobs, `make test-e2e-dr`),
first-class Fork / Clone / Migration (`spec.bootstrapFrom`, `UC-FCM`
`FCM-1`..`FCM-9` with compatibility gates, side-by-side `backup-pvc` forks, and
`object-store-pitr` cutover migrations, `make test-e2e-clone`), Upstream Release
Response (`UC-URR` `.datasmith/dependency-inventory.yaml`,
`.datasmith/upstream-events.yaml`, `make upstream-check`, and deterministic
pure-Go SPDX 2.3 SBOM `make sbom` → `dist/sbom.spdx.json`), Shared-Nothing Raft
HA (`UC-CHA`, 3-Data & 2-Data + 1-Witness, `make test-e2e-ha`), elastic `darray`
workers (`spec.workers`), real-time streaming budgets (`spec.streaming`),
optional Terzo Studio (`spec.studio`), and Standby-only off-cluster DR archiving
& Point-in-Time Recovery (`UC-PITR`, including `DS-33` two-cluster recovery
drill via `make test-e2e-cluster-loss`). External CA certificate issuance, live
zero-downtime streaming/CDC migration, cross-region DNS/bucket replication, and
hosted Cosign/SLSA sealing remain out of scope / platform-managed. See
[the HA contract](docs/ha-contract.md) and
[the use-case tree](.datasmith/use-case-tree.yaml) for the precise 22-node
DataSmithOS capability boundary.

## Install

The primary release format is the plain Kubernetes manifest rendered from
`config/default` (`dist/install.yaml`) paired with the executable DataSmithOS
`v0.124.0` (`DS-31`/`DS-32`) `kind: lifecycle` entry point (`dist/lifecycle.sh`)
and image pin (`dist/image-pin.terzo-operator.txt`):

```sh
./dist/lifecycle.sh install --kubeconfig "$KUBECONFIG" --context "$CONTEXT" --assets dist --out /tmp/terzo-out
```

Supported lifecycle verbs (all accepting only `--kubeconfig`, `--context`,
`--assets`, `--out`, and optional `--infrastructure`): `install`, `upgrade`,
`rollback` (run from the target release's own retained assets per `DS-32`),
`uninstall`, `health`, `diagnostics`, and `service-round-trip` (emits
`<out>/service-round-trip.json` per `DS-29`/`DS-31`). Host-tool floor: POSIX
`sh`, `kubectl`, and `cosign`.

For group/bundle installation under `anynines/a8s-ds-bundle` (`DS-25`, `DS-27`),
[release-manifest.yaml](release-manifest.yaml) declares
`configuration_points: []`: `dist/install.yaml` exposes no operator-level
scalar field replacement points, so Kubernetes installation overlays may
perform only digest-preserving image-registry relocation after verifying the
original artifact digest. Instance-level configuration (such as storage size,
storage class, retention policy, resource requests/limits, ports, and Secret
references) is supplied on each namespaced `Terzo` custom resource.

For development, build and load an image into a cluster, then deploy from the
kustomize source:

```sh
make docker-build IMG=ghcr.io/fischerjulian/terzo-operator:dev
make deploy IMG=ghcr.io/fischerjulian/terzo-operator:dev
```

The install is cluster-wide because the controller watches namespaced `Terzo`
resources in all namespaces. The managed database resources remain namespaced.

## Create an instance

Supply an image containing the `terzo` executable on `PATH`. Pin it by digest
for production use.

```yaml
apiVersion: database.terzo.io/v1alpha1
kind: Terzo
metadata:
  name: city-mobility
  namespace: databases
spec:
  image: ghcr.io/example/terzo@sha256:<digest>
  storage:
    size: 20Gi
    retentionPolicy: Retain
  resources:
    requests:
      cpu: 250m
      memory: 512Mi
    limits:
      cpu: "2"
      memory: 2Gi
```

Inspect convergence and published endpoints:

```sh
kubectl get terzo -n databases
kubectl describe terzo city-mobility -n databases
```

The in-cluster endpoint is:

- `grpc://city-mobility.databases.svc:50051` for Arrow Flight SQL (and `grpc://city-mobility-ro.databases.svc:50051` when `spec.readReplicas > 0` with `spec.objectStore`).

The `Available=True` condition means that Kubernetes reports one ready Pod. The
Pod readiness probe checks the Flight TCP listener; semantic database readiness
is verified in `make test-e2e` and `make tryout-test` by executing a real Terzo
query against the running workload.

## Service binding

`TerzoBinding` (`UC-CSB` / `UC-DSB`) provisions isolated, least-privilege
per-consumer access to a ready `Terzo` instance and publishes a
`servicebinding.io`-compatible consumer Secret (`status.binding.name`) only
after verifying live Arrow Flight SQL TLS Handshake authentication:

```yaml
apiVersion: database.terzo.io/v1alpha1
kind: TerzoBinding
metadata:
  name: app-writer
  namespace: databases
spec:
  instanceName: city-mobility
  role: read-write # read-only | read-write | database-admin
  databases:
    - appdb
  accessModel: credential # or credential-reference (with credentialsSecretRef)
  secretName: app-writer-binding
  rotationGeneration: 1
```

Key guarantees:

- **Least-privilege roles:** `read-only`, `read-write`, and `database-admin`
  (explicitly blocking `files`, `all`, and wildcard `database-admin`).
- **Two access models:** `credential` generates a unique per-binding principal
  and Argon2id PHC hash (`m=19456,t=2,p=1`) composed into owned
  `<instance>-managed-users` without mutating user-owned
  `spec.usersSecretName`; `credential-reference` publishes
  `credentialsSecretRef` without duplicating consumer passwords.
- **`servicebinding.io` projection:** publishes `type`, `provider`, `host`,
  `port`, `uri`, `ca.crt` (when Flight TLS is enabled), `username`/`password`
  (for `credential`) or `credentialsSecretRef` (for `credential-reference`),
  and separates `BackendGranted`, `Published`, and `Revoked` status conditions.
- **In-place rotation & zero-restart instant revocation (`DSB-6`):** bumping
  `spec.rotationGeneration` or deleting the `TerzoBinding` updates
  `<instance>-managed-users` and bumps the live-Pod
  `database.terzo.io/users-sync-hash` annotation (zero Pod restart). Terzo
  reloads `users.txt` and immediately evicts active bearer sessions for the
  rotated/deleted user; the finalizer (`database.terzo.io/binding-cleanup`)
  verifies residual access is rejected before deleting the consumer Secret and
  releasing the binding.

## Backup and restore

`TerzoBackup` archives the instance data PVC (`data-<instanceName>-0`) to a
target backup PersistentVolumeClaim using an owned restricted `batch/v1` Job:

```yaml
apiVersion: database.terzo.io/v1alpha1
kind: TerzoBackup
metadata:
  name: city-mobility-daily
  namespace: databases
spec:
  instanceName: city-mobility
  storageClaimName: city-mobility-backups
```

When the backup Job completes, `TerzoBackup` reports `status.phase: Succeeded`,
`status.artifactPath: /backup/city-mobility-daily.tar.gz`, and
`status.completedAt`.

`TerzoRestore` recovers a `Terzo` instance from a `Succeeded` `TerzoBackup` in
the same namespace via an owned restricted `batch/v1` Job:

```yaml
apiVersion: database.terzo.io/v1alpha1
kind: TerzoRestore
metadata:
  name: city-mobility-restore
  namespace: databases
spec:
  instanceName: city-mobility
  backupName: city-mobility-daily
```

When the restore Job completes, `TerzoRestore` reports `status.phase: Succeeded`,
`status.restoredFrom`, and `status.completedAt`.

### Scheduled backups (`TerzoBackupSchedule`, `UC-SBK`)

`TerzoBackupSchedule` creates deterministic owned `TerzoBackup` CRs (for either
a backup PVC or an off-cluster S3 DR `objectStore`) on a 5-field POSIX cron
schedule or preset (`@hourly`, `@daily`, `@weekly`, `@monthly`) in an IANA
timezone (`UTC` default), with honest freshness SLA monitoring, pause/resume,
concurrency control, and restore-safe bounded history pruning:

```yaml
apiVersion: database.terzo.io/v1alpha1
kind: TerzoBackupSchedule
metadata:
  name: city-mobility-nightly
  namespace: databases
spec:
  instanceName: city-mobility
  schedule: "0 2 * * *"
  timeZone: "Europe/Berlin"
  concurrencyPolicy: Forbid # Forbid | Skip
  startingDeadlineSeconds: 600
  backupTemplate:
    storageClaimName: city-mobility-backups
    databaseName: appdb
    deletionPolicy: Delete # Retain (default) | Delete
  retention:
    successfulBackupsHistoryLimit: 7 # minimum 1 (never auto-prunes sole newest good backup)
    failedBackupsHistoryLimit: 3
```

`status` reports `phase` (`Active`, `Paused`, `Degraded`), `nextScheduleTime`,
`lastSuccessfulTime`, `lastSuccessfulBackupName`, `consecutiveFailures`,
`missedCount`, `skippedCount`, `prunedCount`, `recentRuns` (last 10 runs), and
conditions `ScheduleActive`, `Fresh` (`NoSuccessfulBackupYet` / `BackupFresh` /
`BackupStale` / `ConsecutiveFailures`), `Progressing`, and `Degraded`. Pruning
deletes excess `TerzoBackup` CRs cleanly through `TerzoBackupReconciler`'s
`DBK-2` active-restore guard so active restores are never disrupted.

### Maintenance windows (`Terzo.spec.maintenanceWindow`, `UC-MWM`)

Set `spec.maintenanceWindow` on a `Terzo` instance to defer disruptive rolling
updates (`image-upgrade`, `resource-change`, `secret-rotation`,
`configuration-change`) until a declared IANA-timezone window opens while
keeping initial provisioning and `spec.suspended` toggles immediate:

```yaml
spec:
  maintenanceWindow:
    enabled: true
    schedule: "0 2 * * 0" # Sundays 02:00 Europe/Berlin (DST-safe)
    timeZone: "Europe/Berlin"
    durationMinutes: 120
    blockScheduledBackups: true # default: defer TerzoBackupSchedule while open
```

When `spec.maintenanceWindow` is unset or `enabled: false`,
`status.maintenanceWindow` explicitly reports
`effectiveSchedule: "unrestricted (development default)"` and
`windowOpen: true`. While a window is closed and changes are deferred, the live
StatefulSet stays untouched (`Available=True`, `EffectiveImage` preserved on
the running image), `MaintenanceDeferred=True`, and
`status.maintenanceWindow.pendingOperations` lists every deferred operation
with its `waitingSince` timestamp. Urgent changes can bypass a closed window
via an audited `spec.maintenanceWindow.override` (`security-override` or
`emergency-override`, scoped one-shot by `generation` or `secretHash`) or
automatic `security-override` when a rotated TLS certificate expires within 7
days; every bypass is recorded in `status.maintenanceWindow.overrideAuditTrail`.
See [config/samples/database_v1alpha1_terzo_maintenance.yaml](config/samples/database_v1alpha1_terzo_maintenance.yaml).

## Authentication and TLS

The operator consumes existing Secrets and never copies secret values into the
CR or status. A users Secret must contain `users.txt`, generated with
`terzo --passwd`. A TLS Secret must contain `tls.crt` and `tls.key`.

```yaml
spec:
  usersSecretName: city-mobility-users
  tlsSecretName: city-mobility-tls
```

If a referenced Secret or key is missing, no StatefulSet is created and the
resource reports `Phase=Degraded` with reason `PrerequisiteMissing`. When a
referenced `usersSecretName` or `tlsSecretName` Secret is updated in place,
after validating non-empty required keys (`users.txt`, `tls.crt`, `tls.key`),
the controller recomputes the deterministic metadata-only SHA-256
`database.terzo.io/secret-hash` annotation over `Secret` metadata (`Name`,
`UID`, `ResourceVersion`) without hashing `Secret` data bytes on the
StatefulSet Pod template to trigger a rolling restart. Secret creation and
certificate issuance remain external responsibilities.

## Upgrade and rollback

Update `spec.image` on a `Terzo` resource to perform an in-place StatefulSet
rolling upgrade or rollback while preserving the `data-<name>-0`
PersistentVolumeClaim. `isStatefulSetReady` verifies that
`Containers[0].Image == desiredImage` as well as
`status.currentRevision == status.updateRevision` (when `updateRevision` is
set) on the owned StatefulSet; while the rollout is in progress, the `Terzo`
resource reports `Phase=Progressing` (`Available=False`, `Progressing=True`)
with `status.effectiveImage` preserved on the active image and transitions back
to `Phase=Ready` (`Available=True`) with updated `status.effectiveImage` once
the target revision converges.

To upgrade or roll back the operator itself, run the target release's verified
`lifecycle.sh` asset from its retained `--assets` directory (`DS-31`/`DS-32`):

```sh
./dist/lifecycle.sh upgrade --kubeconfig "$KUBECONFIG" --context "$CONTEXT" --assets dist --out /tmp/terzo-out
./dist/lifecycle.sh rollback --kubeconfig "$KUBECONFIG" --context "$CONTEXT" --assets <target-release-assets> --out /tmp/terzo-out
```

## Uninstall

Delete `TerzoBinding`, `TerzoBackupSchedule`, `Terzo`, `TerzoBackup`, and
`TerzoRestore` instances before removing the operator installation:

```sh
kubectl delete -f dist/install.yaml
```

Whether instance PVCs (`data-<name>-0`) are retained or deleted when a `Terzo`
resource is removed is governed by `spec.storage.retentionPolicy` (`Retain` by
default, or `Delete` when explicitly configured).

## API behavior

- `Terzo`, `TerzoBinding`, `TerzoBackup`, `TerzoBackupSchedule`, and
  `TerzoRestore` are namespaced and own all generated Services, StatefulSets,
  managed/published Secrets, scheduled `TerzoBackup`s, and `batch/v1` Jobs.
- Storage settings are immutable in `v1alpha1`; create a new instance to change them.
- `spec.storage.retentionPolicy` controls the StatefulSet
  `persistentVolumeClaimRetentionPolicy.whenDeleted` behavior (`Retain` by
  default, or `Delete` when explicitly configured; `whenScaled` is always
  `Retain`).
- Image, resource, port, authentication, TLS, and Service-type changes reconcile in place.
- Default storage is `10Gi`; default Arrow Flight SQL port is `50051`.
- `--flight` binds to `0.0.0.0:<flightPort>` when both `usersSecretName` and
  `tlsSecretName` are configured, and `127.0.0.1:<flightPort>` otherwise.
- When `spec.objectStore` and `spec.readReplicas > 0` are configured, the
  operator reconciles a stateless read-replica `Deployment` and `<name>-ro`
  `Service` serving read-only Arrow Flight SQL from shared `object_store`
  snapshots and a local NVMe cache.
- When `spec.studio.enabled` is true, the operator reconciles an optional
  standalone `terzo-studio` browser UI and AI BFF `Deployment` and `Service`
  (`<name>-studio`, read-only by default, restricted PSS non-root, mounting only
  `tls.crt` when Flight TLS is enabled and never mounting `tls.key` or
  `users.txt`) and reports `status.studioEndpoint` and `status.studioReady`.
- Default resource requests are `100m` CPU and `256Mi` memory; limits are `1`
  CPU and `1Gi` memory. Values supplied in the CR override these defaults.
- The Terzo workload and backup/restore Job containers run as UID/GID `65532`,
  with a read-only root filesystem, all Linux capabilities dropped, and no
  service-account token.

## Development

Requirements are Go 1.26.11+, Docker for image/cluster tests, Kind for the
disposable sandbox, and kubectl/kustomize.

```sh
make generate manifests
make test-unit
make test-lifecycle
make test
make test-race
make check-coverage
make lint
make security
make vulncheck
make verify-pin-integrity
make verify-generated
```

`make test` is the primary test command (`make test-unit` runs the fast
fake-client controller suite without `envtest` `etcd`). Detailed claims and
exclusions are in [docs/testing.md](docs/testing.md). The local sandbox is
documented in [tryout/README.md](tryout/README.md).

## Release artifacts

Render and verify a release candidate with a digest-pinned manager image:

```sh
make release-candidate IMG=ghcr.io/fischerjulian/terzo-operator@sha256:<digest>
make verify-release TAG=v0.9.0-rc.1
```

These commands generate and validate `dist/install.yaml`, `dist/lifecycle.sh`,
`dist/image-pin.terzo-operator.txt`, and `dist/sbom.spdx.json` alongside
schema-v3 [release-manifest.yaml](release-manifest.yaml) and
[evidence/slice-33/bundle.yaml](evidence/slice-33/bundle.yaml) (`make verify-release`
verifies schema version 3 via portable Go `hack/verify-release`, including
`DS-33` `recovery.cluster_loss`, `DS-34` `beyond_data`/`consumer_changes` parity,
all seven `DS-31` lifecycle verbs, `DS-35` candidate-marker absence, offline
`image-pin` and `platform_digests` content parity, `dist/lifecycle.sh` POSIX
syntax and shebang, exact SHA-256 digests across all listed release assets
including `evidence_ref`, fresh `kustomize build` parity for `dist/install.yaml`,
and `kubectl apply --dry-run=client` when a cluster is reachable); they do not
push an image, create a tag, or publish a release. Per
[docs/decision-log.md](docs/decision-log.md) (`DL-005`), GitHub Actions
workflows are intentionally absent until at least 2027 so all test and
verification suites execute strictly locally (`T0` venue).

## DataSmithOS

The canon is a git submodule at `.datasmithos`, pinned to release `v0.124.0`.
Repository operating rules are in [AGENTS.md](AGENTS.md), and the project-local
capability and test inventories are under `.datasmith/`.

## License

The operator is licensed under Apache-2.0. Terzo itself is a separate project
licensed under GPL-2.0-or-later; distributing a combined operand image requires
respecting Terzo's license.
