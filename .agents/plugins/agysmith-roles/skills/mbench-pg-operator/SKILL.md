---
name: mbench-pg-operator
description: Kubebuilder v4 + Go operator guidelines for the M-Bench-PG two-CRD PostgreSQL Operator (PostgresInstance and PostgresBackup with PVC pg_dump/pg_restore round-trip).
---

# M-Bench-PG Operator Implementation Skill (`a8s-operator-go`)

## 1. Pre-Scaffolded Workspace (`wsinit`)
- When `bootstrap_mode: kubebuilder` is active, `wsinit` has **already** run `kubebuilder init` and `kubebuilder create api` for `PostgresInstance` and `PostgresBackup`, and pinned `CONTROLLER_TOOLS_VERSION` + `KUBEBUILDER_ASSETS` in `Makefile`.
- **Never** re-run `kubebuilder init`. Run `make manifests generate` after modifying `api/v1alpha1/*_types.go`.

## 2. Controller & Status Subresource Invariants
- Always update `.status` via `r.Status().Update(ctx, obj)` (never `r.Update()` on status changes).
- `PostgresInstance` reconciles:
  1. `Secret` (`<name>-conn`) with generated superuser credentials (`POSTGRES_USER=postgres`, `POSTGRES_PASSWORD`, `PGPASSWORD`).
  2. `PersistentVolumeClaim` (`<name>-data`) using `spec.storage.size` and optional `spec.storage.storageClassName`.
  3. Headless `Service` (`<name>`, port `5432`, `clusterIP: None`).
  4. `StatefulSet` (`<name>`, 1 replica, image `postgres:<spec.version>`, mounting PVC at `/var/lib/postgresql/data` with `PGDATA=/var/lib/postgresql/data/pgdata`).
  5. Status transitions: `Pending -> Provisioning -> Ready` once `StatefulSet.status.readyReplicas == 1`, setting `status.connectionSecret = "<name>-conn"`.
- `PostgresBackup` reconciles:
  1. On `spec.mode == "Backup"`: creates a `batch/v1` `Job` mounting `spec.storage.claimName` at `/backup` and credentials from the target `PostgresInstance`'s connection secret, running `pg_dump -Fc -h <instance-svc> -U postgres -f /backup/<backup-name>.dump postgres`. Updates `status.phase = "Succeeded"` and `status.dumpPath = "/backup/<backup-name>.dump"` when the `Job` succeeds.
  2. On `spec.mode == "Restore"`: looks up the prior `PostgresBackup` named in `spec.restoreFrom`, mounts `spec.storage.claimName` at `/backup`, and runs `pg_restore --clean --if-exists -h <instance-svc> -U postgres -d postgres <dumpPath>`. Updates `status.phase = "Succeeded"` when the `Job` succeeds.

## 3. In-Cluster Image Deployment (`F10`)
- Use `build_and_load_k3d_image` to build the operator image and load it into `k3d` before running `kubectl apply -f config/default`.
