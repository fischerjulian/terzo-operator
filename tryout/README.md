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
`kind-cluster.yaml`. `tryout-test` performs a provisioning smoke only. It waits
for the Pod's Flight TCP listener through the operator's `Available` condition;
it does not execute a Flight SQL query and therefore does not establish
semantic Terzo readiness.

When `TERZO_IMAGE` is absent, the test reports an explicit skip. The operator
image is built from the current checkout and loaded directly into Kind; no
registry push occurs.
