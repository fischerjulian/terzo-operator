# Testing

The machine-readable inventory is `.datasmith/test-manifest.yaml`. This page is
the human entry point.

## Default suite

`make test` regenerates CRDs and deep-copy code, runs formatting and `go vet`,
starts a Kubernetes API server through envtest, and runs all non-E2E Go tests.
`make test-unit` runs the fast `fake.Client` unit suite
(`TestControllerUnitSuite` across `controller_unit_test.go`,
`binding_unit_test.go`, `schedule_unit_test.go`, `ha_unit_test.go`,
`pitr_unit_test.go`, and `studio_unit_test.go`)
with `-race` and coverage profiling without requiring `envtest` `etcd` port
binding. Controller tests (`make test-unit` and `make test-controller`) verify
the exact StatefulSet, Deployment, PDB, Service, Secret, scheduled
`TerzoBackup`, and restricted `batch/v1` Job shape across `Terzo`,
`TerzoBinding`, `TerzoBackup`, `TerzoBackupSchedule`, and `TerzoRestore`,
Secret and backup preconditions, Secret, Binding, Instance, and Restore watch
mapping (`requestsForSecret`, `requestsForBinding`, `requestsForInstance`,
`requestsForRestore`), automatic Pod template metadata-only SHA-256 hash updates
on Secret rotation (`database.terzo.io/secret-hash` over `Name`, `UID`, and
`ResourceVersion` without hashing `Secret` data bytes), Service Binding
(`UC-CSB` & `UC-DSB`: Argon2id credential generation, least-privilege rights
compiler, `credential-reference` without password duplication,
`<instance>-managed-users` composition with locked sentinel, zero-restart
`database.terzo.io/users-sync-hash` Pod sync, real gRPC/TLS Arrow Flight
`/Handshake` verification, `rotationGeneration`, and `DSB-6` finalizer
revocation), Scheduled Backups (`UC-SBK`: 5-field POSIX cron & embedded IANA
timezone parser, `Forbid`/`Skip` concurrency, `startingDeadlineSeconds` missed
windows, `Fresh`/`BackupStale` SLA, consecutive-failure degradation & recovery,
bounded history + `maxAgeSeconds` retention pruning composing with `DBK-2`
active-restore finalizers, and pause/resume), Stop/Start instance suspension and
resumption (`UC-SSI`, `spec.suspended`), Delete Backup with active-restore
dependency guard (`UC-DBK`, `Reason=BackupInUseByRestore`) and archive cleanup
Job (`terzobackup-cleanup-<name>`), shared-nothing 3-Pod & 2-Data+1-Witness HA
lifecycle, role-label syncing, and zero-downtime Switchover rolling upgrades
(`UC-CHA`), elastic `darray` compute workers (`spec.workers`), Terzo Studio
lifecycle, off-cluster DR backup (`TerzoBackup.spec.objectStore`) and
Point-in-Time Recovery (`UC-PITR`, `TerzoRestore.spec.pointInTime`,
`Reason=InstanceNotSuspended` safety guard, CRD CEL immutability), cache-safe
revision-aware in-place upgrade and rollback readiness, PVC `RetentionPolicy`
(`Retain` default and `Delete` override), restricted container posture,
condition semantics, and lifecycle transitions.

`make test-race` runs the non-E2E suite with the Go race detector enabled.
`make check-coverage` unconditionally runs `make test-unit` and verifies that
`internal/controller` statement coverage does not regress below the baseline and
tolerance declared in `.datasmith/coverage-baseline.txt` (`75.0 0.0`).

The envtest suite proves controller behavior against Kubernetes APIs. Semantic
operand readiness, backup/restore round-trip execution, and stateful upgrade and
rollback are verified by the cluster suites below.

## Static, coverage, security, and release checks

```sh
make fmt-check
make vet
make lint
make test-unit
make test-lifecycle
make test-race
make check-coverage
make verify-pin-integrity
make verify-generated
make security
make vulncheck
make upstream-check
make sbom
make verify-release TAG=v0.9.0-rc.1
```

`verify-pin-integrity` checks that the `.datasmithos` gitlink resolves to the
pinned `v0.124.0` commit (`PIN_REF_OVERRIDE`), `.gitmodules` (`GITMODULES_FILE`)
exists, explicitly declares `submodule..datasmithos.path = .datasmithos` and a
non-empty `submodule..datasmithos.url`, and contains no `branch` key, and all 9
active tracked `PIN_SURFACES` (`AGENTS.md`, `README.md`, `.datasmith/repo-layout.yaml`,
`.datasmith/layout.yaml`, `.datasmith/use-case-tree.yaml`,
`.datasmith/test-manifest.yaml`, `docs/testing.md`, `docs/decision-log.md`, and
`handoffs/slice-34__po-to-devctl.yaml`) are non-empty and agree on the exact
token `v0.124.0` with zero stale, unprefixed, pre-release/build-metadata
suffixed, or missing canon pin references (while `make upstream-check`
programmatically verifies `datasmithos.release_ref` on both
`.datasmith/dependency-inventory.yaml` and `.datasmith/upstream-events.yaml`).
`upstream-check` runs portable Go `hack/upstream-watch` (`make upstream-check-live`
for live upstream DataSmithOS tag polling) to verify `.datasmith/dependency-inventory.yaml`
pin alignment against `go.mod`, `Dockerfile`, `.datasmith/repo-layout.yaml`, and
`release-manifest.yaml`, plus `URR-1`..`URR-15` invariants on
`.datasmith/upstream-events.yaml`. `sbom` runs pure-Go `hack/gen-sbom` to emit a
deterministic SPDX 2.3 JSON SBOM at `dist/sbom.spdx.json` validated by
`hack/verify-release`.
`test-lifecycle` executes `scripts/test-lifecycle.sh` to verify the POSIX
`#!/bin/sh` shebang and syntax of `scripts/lifecycle.sh`, exact staged parity
with `dist/lifecycle.sh`, all seven `DS-31`/`DS-32`/`DS-35`/`DS-38` lifecycle
verbs (including idempotent second-run `install`/`upgrade`, `<out>/service-round-trip.json`
schema compliance with all 6/6 steps `PASS` including `binding-use`, and
offline `cosign verify-blob`), and thirteen negative-path rejections.
`verify-generated` fails if `make generate manifests` changes checked-in source
or manifests, and then invokes `make test-lifecycle` and `make verify-pin-integrity`.
`security` and `vulncheck` install pinned Go tools into `bin/`
(running `govulncheck` under `GOTOOLCHAIN=go1.26.11`). `verify-release` validates
the DataSmithOS `v0.124.0` `release-manifest.yaml` (`RELEASE_MANIFEST`, schema
version 3 with `DS-33` `recovery:`, `DS-34` `beyond_data` / `consumer_changes`,
`DS-41` `upgrade.one_way_from`, and `DS-43` `kind: plans` validation) via the portable Go verifier `hack/verify-release` (no PyYAML
dependency) against `dist/install.yaml`, `dist/lifecycle.sh`,
`dist/image-pin.terzo-operator.txt`, `dist/sbom.spdx.json`, and `evidence/slice-33/bundle.yaml`,
enforces all seven `DS-31` lifecycle verbs and `platform_digests` parity, checks
exact SHA-256 digests, verifies `dist/install.yaml` against a fresh
`kustomize build` of `config/default` with that pinned image, and runs
`kubectl apply --dry-run=client` when a cluster is reachable. An unrun security
tool is not a passed gate.

## Cluster & Fault-Injection Tests (L4 / L5)

`make test-e2e` creates a disposable Kind cluster, builds and loads the current
controller image and Terzo operand images (`ghcr.io/fischerjulian/terzo:latest`
and `ghcr.io/fischerjulian/terzo:upgrade-e2e`), installs the primary kustomize
path, checks manager and blocked-prerequisite behavior, provisions a single-node
`Terzo` instance to `Available=True`, executes a real Terzo query to establish
semantic readiness, archives the instance to a backup PVC via `TerzoBackup`,
restores it via `TerzoRestore`, re-verifies the restored database with a Terzo
query, and exercises stateful in-place upgrade (`latest -> upgrade-e2e`) and
rollback (`upgrade-e2e -> latest`) while verifying that `e2edb` data is
preserved across both transitions (`upgrade-smoke` and `rollback-smoke`).

`make test-e2e-ha` provisions a disposable **4-node Multi-AZ Kind cluster**
(`test/e2e/kind-ha-multinode.yaml`: `1 control-plane` + `3 workers` labeled
`topology.kubernetes.io/zone=zone-a`, `zone-b`, `zone-c`; ensure Linux/Colima
`fs.inotify.max_user_instances >= 512`) and runs the dedicated HA,
workload-driven Arrow Flight SQL, fault-injection, and live S3 PITR cluster
suite (`test/e2e/ha_pitr_e2e_test.go`, `CHA-10` / `CHA-12` / `UC-CHA` /
`UC-PITR`) against a hermetic in-cluster S3 endpoint:
- 3-Pod full-mTLS Raft HA cluster (`antiAffinity: hard`, asserted across 3
  distinct worker nodes & 3 zones with node-local PVCs), elastic `darray`
  workers (`spec.workers`), and continuous Standby-side DR WAL archiving
  (`spec.backup.archiveStore`) with zero Primary archive I/O,
- Continuous real Arrow Flight SQL data-plane client (`test/e2e/flight_client.go`,
  TLS + Argon2id + stateless `tzt1.` bearer tokens + signed `TZTK1:` cross-pod
  read tickets + `x-terzo-min-lsn` RYOW) exercising `<name>` and `<name>-ro`
  Services across:
  1. Hard Primary Pod-kill failover (`RPO = 0`),
  2. Real worker-node network partition (`iptables` on Primary worker) proving
     live `"role":"fenced"` self-fencing, direct Flight SQL write rejection
     (`fenced:`), majority commit availability, and automatic heal,
  3. Real hard worker-node / AZ power-off (`docker stop` / `docker start`)
     proving fast Raft failover + live commits while the dead node is powered
     off, followed by automatic node recovery & `StreamWal` catch-up,
  4. Zero-downtime `OnDelete` Switchover rolling upgrade across all 3 nodes,
- `2 Data + 1 Witness` (`BestEffort`, `antiAffinity: hard` asserted across 3
  distinct worker nodes & 3 zones) Standby-zone isolation proving
  Visibility-under-Fault (`status.syncDegraded == true` under live writes,
  returning to `false` on heal) plus Primary-kill failover (Witness never
  promoted),
- Live destructive drop + `TerzoRestore.spec.pointInTime` (`InstanceNotSuspended`
  safety rejection followed by suspended S3 PITR recovery and post-recovery
  Flight SQL verification).

Observed per-fault-class RPO/RTO guarantees, Multi-AZ Kind failure-domain
posture (`CHA-12`), store-alone backup listing (`DS-33`), and known issues are
documented in [`docs/ha-contract.md`](ha-contract.md) (`CHA-11`).

`make test-e2e-binding` creates a fresh disposable Kind cluster, installs the
local `v0.8.0-rc.1` operator and `terzo:latest` image, provisions a TLS-enabled
`Terzo` instance, and exercises the live `TerzoBinding` (`UC-CSB` / `UC-DSB`)
contract over real Arrow Flight SQL TLS (`test/e2e/binding_e2e_test.go`):
1. Distinct per-binding Argon2id principals & `servicebinding.io` Secrets
   (`read-write` writer vs. `read-only` reader) proving live least-privilege
   write rejection for the `read-only` binding while reads succeed;
2. In-place credential rotation via `spec.rotationGeneration` proving immediate
   revocation of the writer's active bearer session and old password while the
   unrelated reader stays uninterrupted;
3. `accessModel: credential-reference` publishing `credentialsSecretRef` with
   zero password duplication and verifying live Flight SQL TLS reads;
4. Finalizer-backed unbind (`DSB-6`) proving active-session eviction and
   re-handshake rejection with **zero Pod restart** (Pod UID unchanged).

`make test-e2e-scheduled-backup` creates a fresh disposable Kind cluster,
installs the local `v0.8.0-rc.1` operator and `terzo:latest` image, provisions a
TLS-enabled `Terzo` instance and backup PVC, and exercises the live
`TerzoBackupSchedule` (`UC-SBK` `SBK-1`..`SBK-9`) contract
(`test/e2e/scheduled_backup_e2e_test.go`):
1. Three consecutive real wall-clock `*/1 * * * *` scheduled MVCC backups
   (staging from a strictly read-only data PVC mount) across distinct mutations
   (`CronMarker1=111`, `CronMarker2=222`, `CronMarker3=333`) proving `Fresh=True`
   and `nextScheduleTime`;
2. Live bounded retention pruning (`successfulBackupsHistoryLimit: 2`,
   `deletionPolicy: Delete`) automatically deleting Run #1 and running
   `terzobackup-cleanup-<run1>` to clean the backup PVC archive (`SBK-6`);
3. Schedule pause (`spec.suspended: true`) transitioning to `Phase=Paused` with
   cleared `nextScheduleTime` (`SBK-3`);
4. Deliberate deletion of `CronMarker3` followed by `TerzoRestore` strictly from
   Run #3 (`status.lastSuccessfulBackupName`), proving `CronMarker3 == 333` over
   live Arrow Flight SQL TLS.

`make test-e2e-maintenance` creates a fresh disposable Kind cluster, installs
the local `v0.8.0-rc.1` operator and `terzo:latest` / `terzo:upgrade-e2e`
images, provisions a TLS-enabled `Terzo` instance with a closed maintenance
window, and exercises the live `UC-MWM` (`MWM-1`..`MWM-10`) contract
(`test/e2e/maintenance_e2e_test.go`):
1. Patching `spec.image` while the window is closed defers the rollout
   (`MaintenanceDeferred=True`, `Available=True`, `EffectiveImage` unchanged,
   `pendingOperations[0].class=image-upgrade` with `waitingSince`), leaves the
   live StatefulSet and Pod UID untouched, and preserves Arrow Flight SQL TLS
   read continuity (`MwmSentinel == 101`);
2. Patching an audited `spec.maintenanceWindow.override` (`security-override`,
   actor `secops`) dispatches the rollout immediately while the window remains
   closed, records `status.maintenanceWindow.overrideAuditTrail[0]`, replaces
   the Pod, and preserves `MwmSentinel == 101`;
3. Deferring a rollback while closed and then shifting `spec.maintenanceWindow`
   to an active schedule (`MWM-9`) opens the window and dispatches the pending
   rollback automatically without an override;
4. Creating a `TerzoBackupSchedule` while the target `Terzo` maintenance window
   is open with `blockScheduledBackups: true` (`MWM-7`) defers scheduled backup
   launch with `Degraded(Reason=MaintenanceWindowActive)` and zero launched
   `TerzoBackup` objects.

`make test-e2e-dr` creates a fresh disposable Kind cluster, builds and loads the
current working-tree controller image and `terzo:latest`, deploys the hermetic
in-cluster S3 archive endpoint, and proves live (`test/e2e/dr_e2e_test.go`):
1. All four closed `DS-24` lifecycle policy defaults (`DL-001`..`DL-004`):
   `deletionProtection: true` blocking deletion until cleared, live kube-apiserver
   CEL allowing mutable `storage.retentionPolicy` (`Retain <-> Delete`) while
   rejecting `storage.size` mutation, `RetainedPVCExists` refusal on same-name
   recreation followed by explicit `adoptExistingPVC: true` preserving
   `GuardSentinel == 4242` over Arrow Flight SQL TLS, and `effectiveStuckCleanupWarningSeconds: 600`;
2. Live `UC-DR` (`DR-1`..`DR-9`): off-cluster S3 DR backup of `DRDB`
   (`DRMarker == 9001`), non-disruptive declarative `failover.mode: rehearsal`
   Job (`FailoverPhase=Verified`, `DrillStatus=current`, `observedRTOSeconds`,
   unchanged primary Pod UID), and suspend-gated `failover.mode: cutover` into
   `dr-standby` followed by unsuspend and Flight SQL TLS read of `DRMarker == 9001`.

`make test-e2e-clone` creates a fresh disposable Kind cluster, builds and loads
the current working-tree controller image and `terzo:latest`, deploys the
hermetic in-cluster S3 archive endpoint, and proves live `UC-FCM` (`FCM-1`..`FCM-9`,
`test/e2e/clone_e2e_test.go`):
1. Compatibility refusal (`BootstrapCompatibilityBlocked`, `FCM-3`) when an
   insecure `branch-fork` omits TLS/auth active on `fcm-source`;
2. Live `branch-fork` (`posture: side-by-side`, `transferPath: backup-pvc`)
   verifying `BranchMarker == 7001`, independent mutation `ForkOnly == 9999`,
   and full source isolation over Arrow Flight SQL TLS;
3. Live `migration` (`posture: cutover`, `transferPath: object-store-pitr`,
   `sourceRetentionPolicy: suspend-on-cutover`) proving live CEL immutability of
   `bootstrapFrom.mode`, mutable `cutoverApproved: true`, transition to
   `CutoverComplete` with automatic source suspension (`fcm-source` `Phase=Suspended`,
   PVC retained for rollback), and post-cutover Flight SQL TLS verification of
   `MigrateMarker == 8002`.

`make test-e2e-cluster-loss` runs the self-managed **Two-Cluster Kind `DS-33`
Cluster-Loss Recovery Drill** (`test/e2e/cluster_loss_drill_test.go`,
`cluster-loss-drill` suite): it starts a standalone external S3 container
(`terzo-drill-s3`) outside Kubernetes, installs `v0.8.0-rc.1` into Cluster A
(`terzo-drill-a`) via `dist/lifecycle.sh install`, proves `DS-38` idempotent
second-run `install`/`upgrade` and the live 6/6 `service-round-trip` (including
live `TerzoBinding` `binding-use`), backs
up `DRILLDB` off-cluster via `TerzoBackup.spec.objectStore`, verifies store-alone
listing via `terzo pitr-window --json`, completely destroys Cluster A (`kind
delete cluster`), installs from published assets into brand-new Cluster B
(`terzo-drill-b`), restores strictly via `TerzoRestore.spec.pointInTime` from
external S3 alone with zero consumer changes, and verifies live `v0.7.0-rc.1` →
`v0.8.0-rc.1` upgrade (including `DS-38 Q-J` `install` refusal) and `DS-32`
rollback to `v0.7.0-rc.1` using `v0.7.0-rc.1`'s own retained assets. Companion
engine-level Rust fault-injection & revocation suites (`ha_chaos`,
`phase7_5_pitr`, `ha_flight`, `phase7_4_scaling`, `binding_revocation`,
`pitr_cli`) live in `../terzo` and are tracked in
`.datasmith/test-manifest.yaml`.

`make tryout-up` creates the separate developer sandbox. `make tryout-test`
requires `TERZO_IMAGE` to exercise workload provisioning and execute a real
Terzo query; without it, the command emits an explicit skip.

Always run `make tryout-down`; cleanup outcome is separate from test outcome.
