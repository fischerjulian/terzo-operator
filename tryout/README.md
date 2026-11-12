# Terzo Operator tryout

This is a disposable local Kind sandbox. It is not production, carries no SLA,
and proves no HA, capacity, production-storage, or release claim. Recreate it;
do not migrate it.

Requirements: Docker, Kind, kubectl, kustomize, and Go.

```sh
make tryout-up
make tryout-test TERZO_IMAGE=registry.example/terzo@sha256:<digest>
make tryout-down
```

The cluster name is `terzo-operator-tryout`, its kubectl context is
`kind-terzo-operator-tryout`, and the Kubernetes node image is pinned in
`kind-cluster.yaml`. `tryout-test` provisions a Terzo instance with TLS and
authentication Secrets, waits for the operator's `Available` condition, and
executes a real Terzo query to establish semantic Terzo readiness.

When `TERZO_IMAGE` is absent, the test reports an explicit skip. The operator
image is built from the current checkout and loaded directly into Kind; no
registry push occurs.
