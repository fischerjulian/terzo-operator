# Decision Log (`terzo-operator`)

This document records durable product-owner (`po`) and maintainer design-gate
decisions and approved `v1alpha1` canon deviations for `terzo-operator` under
DataSmithOS `v0.124.0` (`.datasmithos/reference-model/lifecycle-policy-defaults.md`
`DS-24` and `.datasmithos/product-teams/product-team-uno/roles/devctl/DESIGN_RULES.md`).

Each approved waiver is ratified on `main` by the Repository Maintainer and Product
Owner (`Julian Fischer <julian.fischer@anynines.com>`, `product-team-uno`) prior to
`slice-22` (`v0.6.5`) execution and is cross-referenced in:
- `handoffs/slice-21__po-to-devctl.yaml` and `handoffs/slice-22__po-to-devctl.yaml` (`po -> devctl` design-gate handoffs),
- `docs/architecture.md#lifecycle-policy-defaults-ds-24` (architectural disposition table),
- `evidence/slice-20/bundle.yaml`, `evidence/slice-21/bundle.yaml`, and `evidence/slice-22/bundle.yaml` (`approval_or_waiver_refs`).

---

## Summary Table

| Decision ID | Date | Decided By | Canon Reference | Summary | Scope / Expiration |
| --- | --- | --- | --- | --- | --- |
| `DL-001` | `2026-11-15` (Resolved `2026-12-06`, `slice-31`) | Julian Fischer (`<julian.fischer@anynines.com>`, Maintainer & `po`, `product-team-uno`) | `lifecycle-policy-defaults.md` Entry 1 (Deletion protection) | **Resolved in `slice-31`:** Implemented operator-overridable `Terzo.spec.deletionProtection` (default `false`) and `status.deletionProtection`, backed by `database.terzo.io/deletion-protection` finalizer and `Degraded(Reason=DeletionProtected)` gate; live-verified in `make test-e2e-dr`. | Closed `2026-12-06` (`slice-31`). |
| `DL-002` | `2026-11-15` (Resolved `2026-12-06`, `slice-31`) | Julian Fischer (`<julian.fischer@anynines.com>`, Maintainer & `po`, `product-team-uno`) | `lifecycle-policy-defaults.md` Entry 2 (Data on instance deletion) | **Resolved in `slice-31`:** Separated mutable `Terzo.spec.storage.retentionPolicy` (`Retain` safe default, mutable `Retain <-> Delete` at any time and recorded in `status.effectiveRetentionPolicy`) from immutable `size` and `storageClassName` via updated CEL `XValidation`; live-verified against kube-apiserver in `make test-e2e-dr`. | Closed `2026-12-06` (`slice-31`). |
| `DL-003` | `2026-11-15` (Resolved `2026-12-06`, `slice-31`) | Julian Fischer (`<julian.fischer@anynines.com>`, Maintainer & `po`, `product-team-uno`) | `lifecycle-policy-defaults.md` Entry 3 (Retained data and a new same-name instance) | **Resolved in `slice-31`:** `checkRetainedPVCGuard` visibly refuses creating a new same-name `Terzo` instance while a retained `data-<name>-0` PVC exists (`Degraded`, `Reason=RetainedPVCExists`) unless `spec.storage.adoptExistingPVC: true` is declared; live-verified with Flight SQL data preservation in `make test-e2e-dr`. | Closed `2026-12-06` (`slice-31`). |
| `DL-004` | `2026-11-15` (Resolved `2026-12-06`, `slice-31`) | Julian Fischer (`<julian.fischer@anynines.com>`, Maintainer & `po`, `product-team-uno`) | `lifecycle-policy-defaults.md` Entry 8 (Stuck cleanup warning) | **Resolved in `slice-31`:** Implemented operator-overridable `stuckCleanupWarningSeconds` (default `600` = 10m), `status.effectiveStuckCleanupWarningSeconds`, and `CleanupStuck` condition + Warning event on both `Terzo` and `TerzoBackup` without ever dropping finalizers because time elapsed; verified in `dr_ds24_unit_test.go` and `make test-e2e-dr`. | Closed `2026-12-06` (`slice-31`). |
| `DL-005` | `2026-12-03` | Julian Fischer (`<julian.fischer@anynines.com>`, Maintainer & `po`, `product-team-uno`) | `reference-model/data-service-test-standard.md` (Test venues `T0` local vs. `T1` hosted) | Execute all build, lint, security, unit, envtest, lifecycle, upstream-watch, SPDX SBOM, release-verification, live DR (`make test-e2e-dr`), live Fork/Clone/Migration (`make test-e2e-clone`), Multi-AZ HA/Chaos/PITR (`make test-e2e-ha`), and Two-Cluster `DS-33` Recovery Drill (`make test-e2e-cluster-loss`) gates strictly locally (`T0` venue). Do not create, re-enable, or propose `.github/workflows/` GitHub Actions workflows before 2027. | Standing policy through at least `2026-12-31`; earliest reconsideration in `2027`. |
| `DL-006` | `2026-12-06` | Julian Fischer (`<julian.fischer@anynines.com>`, Maintainer & `po`, `product-team-uno`) | `reference-model/service-interface.md` (`DS-40`..`DS-43`, `service-interface-declared`) | Keep the existing `database.terzo.io/v1alpha1` API group and kinds (`Terzo`, `TerzoBinding`, `TerzoBackup`, `TerzoBackupSchedule`, `TerzoRestore`) non-breaking throughout `v0.9.x`. Defer any breaking one-way rename to `terzo.a8s.anynines.com` (`TerzoInstance`, `TerzoServiceBinding`, Klutch `conditions/v1`, `a8s-terzo-view`/`edit`, `DS-41`) and cluster-scoped Service Plans (`TerzoServicePlan`, `TerzoBindingPlan`, `kind: plans`, `DS-42`/`DS-43`) until explicit maintainer approval for bundle registration (`bundle_registration`) and a dedicated `v1.0.0` migration slice. | Active for `v0.9.x`; re-evaluate upon `anynines/a8s-ds-bundle` registration. |

---

## Detailed Decisions

### `DL-001` — Entry 1 (`DS-24`): Deletion Protection Spec/Status Field (Resolved in `slice-31`)

- **Date:** `2026-11-15` (Resolved `2026-12-06`, `slice-31`)
- **Status:** **Resolved in `slice-31` (`2026-12-06`)** — implemented `Terzo.spec.deletionProtection` (default `false`), `Terzo.status.deletionProtection`, and `database.terzo.io/deletion-protection` finalizer in `internal/controller/lifecycle_policy.go`; live-verified in `make test-e2e-dr`.
- **Decided by:** Julian Fischer (`<julian.fischer@anynines.com>`, Repository Maintainer & Product Owner, `product-team-uno`; `handoffs/slice-21__po-to-devctl.yaml`, `handoffs/slice-22__po-to-devctl.yaml`)
- **Canon Reference:** `.datasmithos/reference-model/lifecycle-policy-defaults.md` Entry 1 (*Deletion protection: Protection exists; off by default; operator-overridable; record on instance: yes*)
- **Context & Rationale:**
  - `Terzo` and `TerzoRestore` manage only in-cluster Kubernetes child resources (`StatefulSet`, `Service`, `batch/v1` `Job`) owned via `ownerReferences` and therefore carry no deletion-blocking finalizer. `TerzoBackup` attaches `database.terzo.io/backup-cleanup` strictly to enforce the `DBK-2` active-restore guard and optional `DeletionPolicy=Delete` archive cleanup, releasing immediately under `Retain` when unblocked.
  - While routine deletion is direct (matching the canon's "off by default" posture), `api/v1alpha1/terzo_types.go` does not expose an operator-overridable `deletionProtection` spec field or status reflection, and the `v0.6.x` patch series (`v0.6.2`..`v0.6.5`) freezes the `v1alpha1` Go API, controller source (`Dockerfile`, `go.mod`, `go.sum`, `cmd/`, `api/`, `internal/`, `config/`), and CRD schemas byte-for-byte against `v0.6.1` commit `8d5afdc` (with `dist/install.yaml` frozen at `sha256:455641d49bac50e655ae491e79a292b5e7f06d852284082c086c13244de153d6` since `v0.6.2` commit `384bf5f`).
- **Decision:**
  - Approve keeping deletion unguarded by default in `v1alpha1` without adding a `deletionProtection` spec/status field on `Terzo`.
  - Defer introducing an operator-overridable `spec.deletionProtection` / `status.deletionProtection` field and accompanying admission/finalizer gate to `v1beta1`.

### `DL-002` — Entry 2 (`DS-24`): Mutable `storage.retentionPolicy` with Immutable `size`/`storageClassName` (Resolved in `slice-31`)

- **Date:** `2026-11-15` (Resolved `2026-12-06`, `slice-31`)
- **Status:** **Resolved in `slice-31` (`2026-12-06`)** — updated CEL `XValidation` on `Terzo.spec.storage` keeps `size` and `storageClassName` immutable while permitting `retentionPolicy` (`Retain <-> Delete`) and `adoptExistingPVC` mutation at any time, surfaced in `status.effectiveRetentionPolicy`; live-verified in `make test-e2e-dr`.
- **Decided by:** Julian Fischer (`<julian.fischer@anynines.com>`, Repository Maintainer & Product Owner, `product-team-uno`; `handoffs/slice-21__po-to-devctl.yaml`, `handoffs/slice-22__po-to-devctl.yaml`)
- **Canon Reference:** `.datasmithos/reference-model/lifecycle-policy-defaults.md` Entry 2 (*Data on instance deletion: Delete by default, consumer-overridable to Retain or back at any time; record on instance: yes*)
- **Context & Rationale:**
  - In `terzo-operator` `v1alpha1`, `Terzo.spec.storage.retentionPolicy` (`+kubebuilder:default=Retain`) and `TerzoBackup.spec.deletionPolicy` (`+kubebuilder:default=Retain`) default to `Retain` while supporting consumer-overridable `Delete` opt-in (`persistentVolumeClaimRetentionPolicy.whenDeleted: Delete` on the owned StatefulSet and cleanup Job `terzobackup-cleanup-<name>` on `TerzoBackup`).
  - Because `terzo-operator` is currently at `service_class: development` and automated scheduled backups (`UC-SBK`) and off-site disaster recovery (`UC-DR`) are deferred, defaulting to `Delete` would risk accidental irreversible data loss when an instance or backup CR is deleted.
  - Furthermore, `Terzo.spec.storage` carries `// IRREVERSIBLE:` + CEL `XValidation` (`self == oldSelf`) in `v1alpha1` because Kubernetes `StatefulSet` `volumeClaimTemplates` are immutable after creation; `TerzoBackup.spec.deletionPolicy` remains mutable at any time (and is a documented recovery path when a cleanup Job fails).
- **Decision:**
  - Approve `Retain` as the default for `Terzo.spec.storage.retentionPolicy` and `TerzoBackup.spec.deletionPolicy` (with consumer-overridable `Delete` opt-in recorded on the CR spec) and approve keeping `Terzo.spec.storage` immutable in `v1alpha1`.
  - Defer separating mutable `retentionPolicy` from immutable PVC size/storageClass and re-evaluating the `Delete` default once `UC-SBK` is realized in `v1beta1`.

### `DL-003` — Entry 3 (`DS-24`): Retained PVC Refusal and Explicit Adoption (Resolved in `slice-31`)

- **Date:** `2026-11-15` (Resolved `2026-12-06`, `slice-31`)
- **Status:** **Resolved in `slice-31` (`2026-12-06`)** — implemented `checkRetainedPVCGuard` (`Phase=Degraded`, `Reason=RetainedPVCExists`) and `Terzo.spec.storage.adoptExistingPVC` in `internal/controller/lifecycle_policy.go`; live-verified with Flight SQL data preservation (`GuardSentinel == 4242`) in `make test-e2e-dr`.
- **Decided by:** Julian Fischer (`<julian.fischer@anynines.com>`, Repository Maintainer & Product Owner, `product-team-uno`; `handoffs/slice-21__po-to-devctl.yaml`, `handoffs/slice-22__po-to-devctl.yaml`)
- **Canon Reference:** `.datasmithos/reference-model/lifecycle-policy-defaults.md` Entry 3 (*Retained data and a new same-name instance: Refuse visibly unless the user declares adoption on the new instance; fixed; record on instance: no*)
- **Context & Rationale:**
  - For backup and restore resources, `TerzoBackupReconciler` enforces the `DBK-2` active-restore guard (`Degraded=True`, `Reason=BackupInUseByRestore`, transition-only Warning event `BackupInUseByRestore`) before finalizer removal whenever any referencing `TerzoRestore` is non-terminal (`Pending` or `Running`), and `TerzoRestoreReconciler` requires an explicit `TerzoRestore` CR and rejects newly created restores targeting a terminating backup.
  - For `Terzo` instances, Kubernetes `StatefulSet` `volumeClaimTemplates` deterministically name the data PVC `data-<name>-0`. When a `Terzo` CR with `retentionPolicy: Retain` is deleted and a new `Terzo` CR with the same name is created in the same namespace, Kubernetes StatefulSet semantics automatically re-bind `data-<name>-0`, and `Terzo.spec.storage` in `v1alpha1` does not expose an explicit PVC-adoption field or pre-existing PVC refusal gate.
- **Decision:**
  - Approve standard Kubernetes `StatefulSet` `volumeClaimTemplates` re-binding of retained `data-<name>-0` PVCs for same-name `Terzo` instances in `v1alpha1` alongside the enforced `DBK-2` active-restore guard on `TerzoBackup`/`TerzoRestore`.
  - Defer an explicit pre-existing `data-<name>-0` PVC refusal check and declarative `adoptExistingPVC` opt-in field on `Terzo` to `v1beta1`.

### `DL-004` — Entry 8 (`DS-24`): Operator-Overridable Stuck Cleanup Warning Threshold (Resolved in `slice-31`)

- **Date:** `2026-11-15` (Resolved `2026-12-06`, `slice-31`)
- **Status:** **Resolved in `slice-31` (`2026-12-06`)** — implemented `spec.stuckCleanupWarningSeconds` (default `600` = 10m), `status.effectiveStuckCleanupWarningSeconds`, and `CleanupStuck` condition + Warning event on both `Terzo` and `TerzoBackup` without ever dropping finalizers because time elapsed; verified in `dr_ds24_unit_test.go` and live in `make test-e2e-dr`.
- **Decided by:** Julian Fischer (`<julian.fischer@anynines.com>`, Repository Maintainer & Product Owner, `product-team-uno`; `handoffs/slice-21__po-to-devctl.yaml`, `handoffs/slice-22__po-to-devctl.yaml`)
- **Canon Reference:** `.datasmithos/reference-model/lifecycle-policy-defaults.md` Entry 8 (*Stuck cleanup warning: Ten minutes after deletion begins, if cleanup is incomplete. Warn and continue retrying; never drop finalizers or claim success because time elapsed; operator-overridable; record on instance: yes*)
- **Context & Rationale:**
  - `Terzo` and `TerzoRestore` carry no finalizers. On `TerzoBackup`, `database.terzo.io/backup-cleanup` is never dropped early because time elapsed, and cleanup operations (`terzobackup-cleanup-<name>`) mount only `/backup` and `/tmp` (never `data-<instanceName>-0`).
  - Rather than waiting 10 minutes from `DeletionTimestamp` or recording an operator-overridable stuck-cleanup threshold on the CR, `TerzoBackupReconciler` surfaces deletion blocks immediately on the first blocked reconcile via transition-only Warning events (`BackupInUseByRestore`, `BackupCleanupFailed`), explicit status conditions (`Degraded=True` with `Reason=BackupInUseByRestore`, or `Phase=Failed` with `Reason=JobFailed`), and bounded requeues (`requeuePrerequisiteDelay`).
- **Decision:**
  - Approve immediate Warning event and condition surfacing with bounded requeue and non-destructive finalizer retention on `TerzoBackup` in `v1alpha1`, waiving an operator-overridable 10-minute stuck-cleanup threshold field recorded on the instance.
  - Defer an operator-overridable stuck-cleanup warning threshold recorded on instance spec/status to `v1beta1`.

### `DL-005` — Local-Only Test & Gate Execution Posture (No GitHub Actions Before 2027)

- **Date:** `2026-12-03`
- **Status:** Active standing policy (ratified by Product Owner on `main`)
- **Decided by:** Julian Fischer (`<julian.fischer@anynines.com>`, Repository Maintainer & Product Owner, `product-team-uno`)
- **Canon Reference:** `.datasmithos/reference-model/data-service-test-standard.md` (*Test venues and attested local runs*)
- **Context & Rationale:**
  - All quality gates (static analysis, `gosec`, `govulncheck`, unit/coverage, `envtest` + `-race`, `make test-lifecycle`, portable Go `make verify-release`, single-node `make test-e2e`, 4-node Multi-AZ Kind `make test-e2e-ha`, and two-cluster `DS-33` `make test-e2e-cluster-loss`) run reproducibly and with zero cloud cost on the local `T0` developer workstation (Colima + Kind).
  - Hosted GitHub Actions workflows under `.github/workflows/` were intentionally removed (`9bfb0e0`) and will not be re-introduced before 2027.
- **Decision:**
  - Keep `.github/workflows/` absent and run all tests and verification gates strictly locally (`T0` venue).
  - Do not create, re-enable, or schedule GitHub Actions workflows before `2027`; report hosted-CI-dependent conformance predicates/metrics (`ci-liveness`, `canon-update-signal`, `M8`, `M9`) transparently as local-only omissions rather than fabricating hosted claims.

### `DL-006` — `DS-40`..`DS-43`: Deferred `a8s` Service Interface Rename & Service Plans (`v0.9.x` Stability)

- **Date:** `2026-12-06` (`slice-34`)
- **Status:** Active for `v0.9.x`
- **Decided by:** Julian Fischer (`<julian.fischer@anynines.com>`, Repository Maintainer & Product Owner, `product-team-uno`)
- **Canon Reference:** `.datasmithos/reference-model/service-interface.md` (`DS-40`, `DS-42`), `.datasmithos/runbooks/operational/api-rename-migration.md` (`DS-41`), `.datasmithos/schemas/canon/data-service-release-manifest.yaml` (`DS-43`), `.datasmithos/schemas/execution/consumer-repo-layout.yaml` (`service-interface-declared`)
- **Context & Rationale:**
  - DataSmithOS `v0.124.0` is an additive canon release introducing the unified `a8s` service interface (`<service>.a8s.anynines.com`, `<Svc>Instance`, `<Svc>ServiceBinding`, `spec.instanceRef`, Klutch `conditions/v1`, `<binding>-creds`, aggregated ClusterRoles), the declared one-way API rename path (`DS-41`), and cluster-scoped Service Plans (`<Svc>ServicePlan`, `<Svc>BindingPlan`, `kind: plans` asset, `DS-42`/`DS-43`).
  - Under `schemas/execution/consumer-repo-layout.yaml`, the new advisory predicate `service-interface-declared` (`introduced_in: v0.124.0`) applies only to repositories that declare `bundle_registration` in `.datasmith/repo-layout.yaml` and ship CRDs, and grants a one-pin-bump reporting window on first adoption.
  - `terzo-operator` does not yet declare `bundle_registration` in `.datasmith/repo-layout.yaml` (registration in private `anynines/a8s-ds-bundle` `registry.yaml` remains unconfirmed) and just published `v0.9.0-rc.1` on `database.terzo.io/v1alpha1`.
- **Decision:**
  - Adopt the DataSmithOS `v0.124.0` canon pin (`941a4b35`) and add `DS-41` (`upgrade.one_way_from`) and `DS-43` (`kind: plans` / `configuration_points`) schema validation to `hack/verify-release` immediately in `slice-34`.
  - Keep `database.terzo.io/v1alpha1` (`Terzo`, `TerzoBinding`, `TerzoBackup`, `TerzoBackupSchedule`, `TerzoRestore`) non-breaking for `v0.9.x`, and defer any one-way API rename to `terzo.a8s.anynines.com` (`DS-40`/`DS-41`) and cluster-scoped Service Plans (`DS-42`/`DS-43`) to a dedicated maintainer-approved future slice.
