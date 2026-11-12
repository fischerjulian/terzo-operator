# Testing

The machine-readable inventory is `.datasmith/test-manifest.yaml`. This page is
the human entry point.

## Default suite

`make test` regenerates CRDs and deep-copy code, runs formatting and `go vet`,
starts a Kubernetes API server through envtest, and runs all non-E2E Go tests.
Controller tests verify the exact StatefulSet and Service shape, Secret
preconditions, restricted container posture, condition semantics, and the
transition from progressing to ready.

The suite proves controller behavior against Kubernetes APIs. It does not run a
Terzo binary, execute a query, or prove durability, upgrades, backup/restore,
HA, capacity, or production storage behavior.

## Static and security checks

```sh
make fmt-check
make vet
make lint
make verify-generated
make security
make vulncheck
```

`verify-generated` fails if `make generate manifests` changes checked-in source
or manifests. `security` and `vulncheck` install pinned Go tools into `bin/`.
An unrun security tool is not a passed gate.

## Cluster tests

`make test-e2e` creates a disposable Kind cluster, builds and loads the current
controller image, installs the primary kustomize path, and checks manager and
blocked-prerequisite behavior. It requires Docker and Kind. The test makes no
operand claim.

`make tryout-up` creates the separate developer sandbox. `make tryout-test`
requires `TERZO_IMAGE` to exercise workload provisioning; without it, the
command emits an explicit skip. A real Flight SQL query suite is still
unrealized and is required before semantic create readiness can be claimed.

Always run `make tryout-down`; cleanup outcome is separate from test outcome.
