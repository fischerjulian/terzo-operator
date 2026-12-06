---
audience: agent
type: reference + how-to
owner: product-team-uno / devctl
maturity: Draft
applies_to_version: v0.9.0-rc.1
applies_to_canon_version: v0.124.0
last_reviewed: "2026-12-06"
engagement_mode: brownfield
autonomy_mode: assisted
size_budget_bytes: 32768
---

# Agent guide

## Operating canon

This repository is operated under DataSmithOS v0.124.0. Engagement mode is
`brownfield`; autonomy mode is `assisted`. Read every file listed below before
the first task step. This is the neutral instruction core for every runtime.

@.datasmithos/reference-model/core-principles.md
@.datasmithos/reference-model/glossary.md
@.datasmithos/product-teams/product-team-uno/README.md
@.datasmithos/product-teams/product-team-uno/shared/OPERATING_RULES.md
@.datasmithos/product-teams/product-team-uno/shared/DELIVERY_CONTRACT.md
@.datasmithos/product-teams/product-team-uno/shared/PRODUCT_CONTEXT.md
@.datasmithos/product-teams/product-team-uno/shared/REPO_WRITEBACK_POLICY.md
@.datasmithos/product-teams/product-team-uno/shared/SECURITY_USE_BOUNDARY.md
@.datasmithos/product-teams/product-team-uno/shared/TEAM_MEMORY_RULES.md

Domain index (pointer, do not import): `.datasmithos/reference-model/README.md`.
Task map (pointer): `.datasmithos/runtimes/task-load-map.yaml`. State the task
key, then load only its `entry` and `load` files. A devctl session additionally
loads the whole devctl role pack and exactly this stack triplet:

- `.datasmithos/cookbooks/operator-sdk-go-v1.md`
- `.datasmithos/quality/profiles/operator-sdk-go-v1.md`
- `.datasmithos/quality/gates/operator-sdk-go-v1.md`

The default entry role is `po`; implementation work is handed to `devctl`.
Registry publication, cluster mutation outside the disposable tryout cluster,
tag creation, and release publication require human approval per action.

## 1. Repository map

- `api/v1alpha1/`: source CRD types. Edit here, then run `make generate manifests`.
- `internal/controller/`: reconciliation and its envtest coverage.
- `cmd/`: controller-manager entry point.
- `config/`: kustomize install source. `config/crd/bases/` and
  `config/rbac/role.yaml` are generated; never hand-edit them.
- `test/e2e/`: isolated Kind lifecycle smoke (`make test-e2e`), live `UC-CSB`/`UC-DSB` Service Binding E2E (`make test-e2e-binding`), live `UC-SBK` Scheduled Backup E2E (`make test-e2e-scheduled-backup`), live `UC-MWM` Maintenance Window E2E (`make test-e2e-maintenance`), live `UC-DR` & `DS-24` Disaster Recovery E2E (`make test-e2e-dr`), live `UC-FCM` Fork/Clone/Migration E2E (`make test-e2e-clone`), 4-node Multi-AZ HA, network-partition, worker-node power-loss & live S3 PITR E2E (`make test-e2e-ha`), and two-cluster `DS-33` cluster-loss recovery drill (`make test-e2e-cluster-loss`).
- `tryout/`: disposable local sandbox, not a supported production environment.
- `.datasmith/`: use-case tree (`.datasmith/use-case-tree.yaml`), test manifest
  (`.datasmith/test-manifest.yaml`), upstream dependency inventory & event ledger
  (`.datasmith/dependency-inventory.yaml`, `.datasmith/upstream-events.yaml`), and
  DataSmithOS layout declaration (`.datasmith/repo-layout.yaml` and `.datasmith/layout.yaml`).
- `hack/`: portable zero-dep Go release verifier (`hack/verify-release`), `UC-URR`
  upstream inventory/ledger checker (`hack/upstream-watch`), and pure-Go SPDX-2.3
  SBOM generator (`hack/gen-sbom`).
- `docs/`: architecture, HA behavior contract (`docs/ha-contract.md`), API, test guidance, and compliance records
  (`docs/compliance/records/`).
- `evidence/<slice_id>/bundle.yaml`: authoritative completion evidence.
- `handoffs/`: schema-conformant `po`/`devctl` role handoffs.
- `scripts/`: source `kind: lifecycle` entry point (`scripts/lifecycle.sh`, staged to `dist/lifecycle.sh`) and contract tests (`scripts/test-lifecycle.sh`).
- `.datasmithos/`: read-only DataSmithOS v0.124.0 git submodule.
- `dist/`: generated release artifacts; do not hand-edit.

Planning intent authority is `.datasmith/use-case-tree.yaml` (and
`.datasmith/roadmap.yaml` when present); delivery-flow state is tracked in
`.agentsmith/plan.md` as declared in `.datasmith/repo-layout.yaml`. Flow state
is not otherwise inferred from TODO comments. Per `docs/decision-log.md`
(`DL-005`), GitHub Actions workflows under `.github/workflows/` are intentionally
absent and will not be reconsidered before 2027: run all tests and gates strictly
locally (`T0` venue) and never create or re-enable GitHub Actions workflows.
For group deployment (DS-25), this operator belongs to the target bundle
`anynines/a8s-ds-bundle` under its bundle installation contract
(`anynines/a8s-ds-bundle` `canon/BUNDLE_CONTRACT.md` and
`.datasmithos/product-teams/product-team-uno/shared/DELIVERY_CONTRACT.md`), with
its member installation interface published in `release-manifest.yaml`. The
repository is not yet registered in `anynines/a8s-ds-bundle`; do not claim
registration until a confirmed registry commit is recorded.

## 2. Tool-permission contour

Agent-editable paths are `api/`, `internal/`, `cmd/`, `scripts/`, `test/`, `tryout/`,
`docs/`, `.datasmith/`, `release-manifest.yaml`,
`Dockerfile`, `Makefile`, `PROJECT`, and `README.md`.
Generated/read-only paths are `config/crd/bases/`, `config/rbac/role.yaml`,
`dist/`, `bundle/`, and `go.sum` except through their generators.

Safe unattended commands include `make build`, `make test`, `make test-unit`,
`make test-lifecycle`, `make lint`, `make vet`, `make generate`, `make manifests`,
`make upstream-check`, `make sbom`, `make verify-generated`, and `make verify-pin-integrity`.
Dependency upgrades, CRD compatibility changes, `make bundle`, and any RBAC or
network-policy widening require review. Do not push images, create tags,
publish releases, or mutate a non-tryout cluster without explicit approval.

## 3. Safe vs. unsafe operations

Use the Kubernetes context named by `TRYOUT_CONTEXT` only for sandbox mutation;
the default is `kind-terzo-operator-tryout`. Inspect the active context before
every apply or delete. Never delete a CRD from a shared cluster. Never use
`git clean -fdx`, force-push, rewrite a tag, print Secret data, or log a Terzo
connection string containing credentials. Regeneration is safe only when its
source changes are part of the same slice and the generated diff is reviewed.

## 4. Build, test, lint reference

Run the cheapest relevant checks first:

| Activity | Command |
| --- | --- |
| Generate code and manifests | `make generate manifests` |
| Compile | `make build` |
| Fast unit suite | `make test-unit` |
| Primary test suite | `make test` |
| Controller envtest | `make test-controller` |
| Static checks | `make vet lint` |
| Generated drift and pin integrity | `make verify-generated` / `make verify-pin-integrity` |
| Live Service Binding E2E (`UC-CSB`/`UC-DSB`) | `make test-e2e-binding` |
| Live Scheduled Backup E2E (`UC-SBK`) | `make test-e2e-scheduled-backup` |
| Live Maintenance Window E2E (`UC-MWM`) | `make test-e2e-maintenance` |
| Live Disaster Recovery & `DS-24` E2E (`UC-DR`) | `make test-e2e-dr` |
| Live Fork/Clone/Migration E2E (`UC-FCM`) | `make test-e2e-clone` |
| Upstream inventory/ledger & SPDX-2.3 SBOM (`UC-URR`) | `make upstream-check && make sbom` |
| Multi-AZ HA, Chaos & S3 PITR E2E | `make test-e2e-ha` |
| Two-Cluster DS-33 Recovery Drill | `make test-e2e-cluster-loss` |
| Disposable cluster smoke | `make tryout-up && make tryout-test` |
| Teardown | `make tryout-down` |

`make test` is the primary interface. See `.datasmith/test-manifest.yaml` and
`docs/testing.md` for claims, prerequisites, and honest exclusions.

## 5. MCP-endpoint inventory

No MCP endpoint is required. `kubectl` may inspect and mutate only the declared
disposable Kind context. No registry write or external production cluster is
exposed to unattended work.

## 6. How-Tos

### Add or change a CRD field

Edit `api/v1alpha1/terzo_types.go`, add validation/default markers, update the
controller test that proves the rendered resource semantics, run
`make generate manifests`, then review generated CRD and RBAC diffs. A breaking
field change needs a version/conversion design before implementation.

### Trace a reconcile problem

Start at the `Terzo` condition reason and Kubernetes event, find that reason in
`internal/controller/terzo_controller.go`, reproduce it in
`internal/controller/terzo_controller_test.go`, and fix the failing test path.
Do not synchronize with `time.Sleep`; assert status or watch state.

### Change the Terzo operand image or arguments

Update the API or desired StatefulSet builder, preserve digest support and the
restricted security context, assert the exact `Args`, mounts, resources, and
probes in envtest, then run `make test verify-generated`. A release image must
be digest-pinned in the rendered install artifact.

## 7. Anti-patterns

- Treating StatefulSet or Pod existence as semantic Terzo readiness.
- Hand-editing generated CRDs or RBAC.
- Adding a finalizer for resources Kubernetes garbage collection already owns.
- Using nondeterministic child names or creating children without owner references.
- Writing `.status` without `retry.RetryOnConflict`.
- Returning success while an internal timer is the only future wake-up source.
- Reading or logging Secret values beyond the prerequisite key check and `TerzoBinding` managed-users composition (never log passwords, hashes, or connection strings).
- Claiming any capability (external CA issuance, live zero-downtime CDC
  migration, hosted Cosign/SLSA sealing, or cross-region DNS/bucket replication)
  when the use-case tree says the capability is out of scope or platform-managed.

## 8. Try-it sandbox pointer

See `tryout/README.md`. It is disposable, local, single-node, and provides no
SLA, HA, capacity, production-storage, or release evidence. Recreate it rather
than migrate it. Only an actual Terzo client operation can establish semantic
operand readiness; the controller's TCP probe establishes process reachability.

## 9. Freshness metadata

The YAML frontmatter is authoritative. Update `last_reviewed` whenever a
section or quoted command changes, and change the DataSmithOS prose pin in the
same commit as the `.datasmithos` gitlink.
