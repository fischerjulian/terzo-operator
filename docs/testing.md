# Testing

The machine-readable inventory is `.datasmith/test-manifest.yaml`. This page is
the human entry point.

## Default suite

`make test` regenerates CRDs and deep-copy code, runs formatting and `go vet`,
starts a Kubernetes API server through envtest, and runs all non-E2E Go tests.
Controller tests (`make test-controller`) verify the exact StatefulSet, Service,
and restricted `batch/v1` Job shape across `Terzo`, `TerzoBackup`, and
`TerzoRestore`, Secret and backup preconditions, PVC `RetentionPolicy`
(`Retain` default and `Delete` override), restricted container posture,
condition semantics, and lifecycle transitions.

`make test-race` runs the non-E2E suite with the Go race detector enabled.
`make check-coverage` verifies that `internal/controller` statement coverage
does not regress below `.datasmith/coverage-baseline.txt`.

The envtest suite proves controller behavior against Kubernetes APIs. Semantic
operand readiness and backup/restore round-trip execution are verified by the
cluster suites below.

## Static, coverage, and security checks

```sh
make fmt-check
make vet
make lint
make test-race
make check-coverage
make verify-generated
make security
make vulncheck
```

`verify-generated` fails if `make generate manifests` changes checked-in source
or manifests. `security` and `vulncheck` install pinned Go tools into `bin/`
(running `govulncheck` under `GOTOOLCHAIN=go1.26.11`). An unrun security tool is
not a passed gate.

## Cluster tests

`make test-e2e` creates a disposable Kind cluster, builds and loads the current
controller image and Terzo operand image, installs the primary kustomize path,
checks manager and blocked-prerequisite behavior, provisions a `Terzo` instance
to `Available=True`, executes a real Terzo query to establish semantic
readiness, archives the instance to a backup PVC via `TerzoBackup`, restores it
via `TerzoRestore`, and re-verifies the restored database with a Terzo query.

`make tryout-up` creates the separate developer sandbox. `make tryout-test`
requires `TERZO_IMAGE` to exercise workload provisioning and execute a real
Terzo query; without it, the command emits an explicit skip.

Always run `make tryout-down`; cleanup outcome is separate from test outcome.
