# Testing

The machine-readable inventory is `.datasmith/test-manifest.yaml`. This page is
the human entry point.

## Default suite

`make test` regenerates CRDs and deep-copy code, runs formatting and `go vet`,
starts a Kubernetes API server through envtest, and runs all non-E2E Go tests.
`make test-unit` runs the fast `fake.Client` unit suite
(`TestControllerUnitSuite` in `internal/controller/controller_unit_test.go`)
with `-race` and coverage profiling without requiring `envtest` `etcd` port
binding. Controller tests (`make test-unit` and `make test-controller`) verify
the exact StatefulSet, Service, and restricted `batch/v1` Job shape across
`Terzo`, `TerzoBackup`, and `TerzoRestore`, Secret and backup preconditions,
Secret and Restore watch mapping (`requestsForSecret`, `requestsForRestore`),
automatic Pod template metadata-only SHA-256 hash updates on Secret rotation
(`database.terzo.io/secret-hash` over `Name`, `UID`, and `ResourceVersion`
without hashing `Secret` data bytes), Stop/Start instance suspension and
resumption (`UC-SSI`, `spec.suspended`), Delete Backup with active-restore
dependency guard (`UC-DBK`, `Reason=BackupInUseByRestore`) and archive cleanup
Job (`terzobackup-cleanup-<name>`), cache-safe revision-aware in-place upgrade
and rollback readiness (`Containers[0].Image == desiredImage` and
`currentRevision == updateRevision`) with `status.effectiveImage` preserved
while `Progressing`, PVC `RetentionPolicy` (`Retain` default and `Delete`
override), restricted container posture, condition semantics, and lifecycle
transitions.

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
make verify-release TAG=v0.7.0-rc.1
```

`verify-pin-integrity` checks that the `.datasmithos` gitlink resolves to the
pinned `v0.122.0` commit (`PIN_REF_OVERRIDE`), `.gitmodules` (`GITMODULES_FILE`)
exists, explicitly declares `submodule..datasmithos.path = .datasmithos` and a
non-empty `submodule..datasmithos.url`, and contains no `branch` key, and all 9
active tracked `PIN_SURFACES` (`AGENTS.md`, `README.md`, `.datasmith/repo-layout.yaml`,
`.datasmith/layout.yaml`, `.datasmith/use-case-tree.yaml`,
`.datasmith/test-manifest.yaml`, `docs/testing.md`, `docs/decision-log.md`, and
`handoffs/slice-25__po-to-devctl.yaml`) are non-empty and agree on the exact
token `v0.122.0` with zero stale, unprefixed, pre-release/build-metadata
suffixed, or missing canon pin references.
`test-lifecycle` executes `scripts/test-lifecycle.sh` to verify the POSIX
`#!/bin/sh` shebang and syntax of `scripts/lifecycle.sh`, exact staged parity
with `dist/lifecycle.sh`, all seven `DS-31`/`DS-32` lifecycle verbs (including
`<out>/service-round-trip.json` schema compliance and offline `cosign verify-blob`),
and six negative-path rejections.
`verify-generated` fails if `make generate manifests` changes checked-in source
or manifests, and then invokes `make test-lifecycle` and `make verify-pin-integrity`.
`security` and `vulncheck` install pinned Go tools into `bin/`
(running `govulncheck` under `GOTOOLCHAIN=go1.26.11`). `verify-release` validates
the DataSmithOS `v0.122.0` schema-v2 `release-manifest.yaml` (`RELEASE_MANIFEST`)
against `dist/install.yaml`, `dist/lifecycle.sh`, `dist/image-pin.terzo-operator.txt`,
and `evidence/slice-25/bundle.yaml`, enforces all seven `DS-31` lifecycle verbs
and `platform_digests` parity in `dist/image-pin.terzo-operator.txt`, checks
exact SHA-256 digests, verifies `dist/install.yaml` against a fresh
`kustomize build` of `config/default` with that pinned image, and runs
`kubectl apply --dry-run=client` when a cluster is reachable. An unrun security
tool is not a passed gate.

## Cluster tests

`make test-e2e` creates a disposable Kind cluster, builds and loads the current
controller image and Terzo operand images (`ghcr.io/fischerjulian/terzo:latest`
and `ghcr.io/fischerjulian/terzo:upgrade-e2e`), installs the primary kustomize
path, checks manager and blocked-prerequisite behavior, provisions a `Terzo`
instance to `Available=True`, executes a real Terzo query to establish semantic
readiness, archives the instance to a backup PVC via `TerzoBackup`, restores it
via `TerzoRestore`, re-verifies the restored database with a Terzo query, and
exercises stateful in-place upgrade (`latest -> upgrade-e2e`) and rollback
(`upgrade-e2e -> latest`) while verifying that `e2edb` data is preserved across
both transitions (`upgrade-smoke` and `rollback-smoke`).

`make tryout-up` creates the separate developer sandbox. `make tryout-test`
requires `TERZO_IMAGE` to exercise workload provisioning and execute a real
Terzo query; without it, the command emits an explicit skip.

Always run `make tryout-down`; cleanup outcome is separate from test outcome.
