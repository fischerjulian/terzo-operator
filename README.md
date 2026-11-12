# terzo-operator

`terzo-operator` is a Kubernetes operator for running one durable
[Terzo](https://github.com/fischerjulian/terzo) spatio-temporal database server
per `Terzo` custom resource. It is built with Operator SDK and Go and follows
the DataSmithOS operator stack pinned at `v0.117.0`.

The current `v1alpha1` scope creates:

- a single-replica StatefulSet with a persistent volume;
- an internal headless Service and a client-facing Service;
- Arrow Flight SQL and SECONDO-compatible endpoints;
- optional user authentication and Flight SQL TLS from existing Secrets;
- progress, availability, and degraded conditions with Kubernetes Events.

This is an early development release. It does **not** claim HA, backup,
restore, generated credentials, automatic certificate management, or semantic
database readiness. See [the use-case tree](.datasmith/use-case-tree.yaml) for
the precise capability boundary.

## Install

The primary release format is the plain Kubernetes manifest rendered from
`config/default`. Published releases should provide `dist/install.yaml` with a
digest-pinned controller image:

```sh
kubectl apply -f dist/install.yaml
```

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

The in-cluster endpoints are:

- `grpc://city-mobility.databases.svc:50051` for Arrow Flight SQL;
- `tcp://city-mobility.databases.svc:1234` for the SECONDO protocol.

The `Available=True` condition currently means that Kubernetes reports one
ready Pod. The Pod readiness probe checks the Flight TCP listener; it is not a
substitute for a real Flight SQL query.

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
resource reports `Phase=Degraded` with reason `PrerequisiteMissing`. Secret
issuance and rotation remain external responsibilities.

## API behavior

- The resource is namespaced and owns all generated Services and the StatefulSet.
- Storage settings are immutable in `v1alpha1`; create a new instance to change them.
- Image, resource, port, authentication, TLS, and Service-type changes reconcile in place.
- Default storage is `10Gi`; default ports are `50051` and `1234`.
- Default resource requests are `100m` CPU and `256Mi` memory; limits are `1`
  CPU and `1Gi` memory. Values supplied in the CR override these defaults.
- The Terzo container runs as UID/GID `65532`, with a read-only root filesystem,
  all Linux capabilities dropped, and no service-account token.

## Development

Requirements are Go 1.26.10+, Docker for image/cluster tests, Kind for the
disposable sandbox, and kubectl/kustomize.

```sh
make generate manifests
make test
make lint
make verify-generated
```

`make test` is the primary test command. Detailed claims and exclusions are in
[docs/testing.md](docs/testing.md). The local sandbox is documented in
[tryout/README.md](tryout/README.md).

## Release artifacts

Render a release candidate only with a digest-pinned manager image:

```sh
make release-candidate IMG=ghcr.io/fischerjulian/terzo-operator@sha256:<digest>
make verify-release TAG=v0.1.0
```

These commands generate and validate `dist/install.yaml`; they do not push an
image, create a tag, or publish a release.

## DataSmithOS

The canon is a git submodule at `.datasmithos`, pinned to release `v0.117.0`.
Repository operating rules are in [AGENTS.md](AGENTS.md), and the project-local
capability and test inventories are under `.datasmith/`.

## License

The operator is licensed under Apache-2.0. Terzo itself is a separate project
licensed under GPL-2.0-or-later; distributing a combined operand image requires
respecting Terzo's license.
