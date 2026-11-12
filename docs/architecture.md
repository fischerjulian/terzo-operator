# Architecture

One controller reconciles one namespaced `Terzo` kind. A resource owns a client
Service, a headless Service, and a single-replica StatefulSet. The StatefulSet
owns its PVC through `volumeClaimTemplates`.

Reconciliation is level-driven and uses deterministic child names plus
server-side apply under the `terzo-operator` field manager. The controller
watches the CR, owned Services/StatefulSets, and Secrets referenced by a CR.
Missing Secret prerequisites produce a Degraded condition and a bounded
requeue; they do not create a predictably failing workload.

No finalizer is used because every managed resource in this version is inside
Kubernetes and carries an owner reference. This is deliberate: a finalizer
would add a failure mode without guarding an external cleanup action. PVC
retention semantics still need an explicit product decision before deletion is
called complete.

The current readiness chain is:

1. API validation accepts the CR.
2. Referenced Secret keys exist.
3. Desired Kubernetes resources apply successfully.
4. The StatefulSet reports its one replica ready.
5. Status publishes `Available=True` and in-cluster endpoints.

Step 4 is process reachability, not semantic database readiness. A release-grade
create flow must add a real Terzo client query as step 5 and only then publish
semantic availability.
