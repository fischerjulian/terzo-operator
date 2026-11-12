---
name: operator-sdk-go-v1
description: Canonical Kubebuilder v4 + Go Kubernetes Operator skill backed by DataSmithOS (operator-sdk-go-v1 cookbook, quality profile, and gates) for building, testing, and deploying anynines/a8s data service operators.
---

# `operator-sdk-go-v1` — Canonical Go Kubernetes Operator Skill (`DataSmithOS`)

## 1. Read-Only `DataSmithOS` Canon References
When implementing or reviewing a Go Kubernetes operator slice, consult the read-only `DataSmithOS` canon triplet (`../DataSmithOS`):
- **Stack Cookbook:** `../DataSmithOS/cookbooks/operator-sdk-go-v1.md` & `../DataSmithOS/cookbooks/operator-sdk-go-v1-release-architecture.md`
- **Quality Profile:** `../DataSmithOS/quality/profiles/operator-sdk-go-v1.md`
- **Quality Gates:**
  - Core Operator Gate: `../DataSmithOS/quality/gates/operator-sdk-go-v1.md`
  - Backup & Recovery: `../DataSmithOS/quality/gates/backup-recovery.md`
  - Upgrade & Drift Convergence: `../DataSmithOS/quality/gates/upgrade-drift-convergence.md`
  - Observability: `../DataSmithOS/quality/gates/observability.md`

## 2. Deterministic Greenfield Bootstrap (`wsinit` + `F13`)
- When `bootstrap_mode: kubebuilder` is active in a v3 handoff, `wsinit` has **already** run `kubebuilder init` and `kubebuilder create api` for all declared `kinds` before the first LLM turn, and pinned `CONTROLLER_TOOLS_VERSION` + `KUBEBUILDER_ASSETS` in `Makefile`.
- **Never** re-run `kubebuilder init` or `kubebuilder create api` for pre-scaffolded kinds.
- Always run `make manifests generate` after modifying `api/<version>/*_types.go`.

## 3. Reconciler & Status Subresource Discipline
- **Status Subresource:** Always persist `.status` updates via `r.Status().Update(ctx, obj)` or `r.Status().Patch(ctx, obj, ...)` — never rely on `r.Update(ctx, obj)` to mutate `.status`.
- **Standard Conditions:** Use `k8s.io/apimachinery/pkg/api/meta.SetStatusCondition(&obj.Status.Conditions, metav1.Condition{...})` with explicit `Type`, `Status`, `Reason`, and `Message`.
- **Owner References:** Set `ctrl.SetControllerReference(owner, child, r.Scheme)` on all owned child resources (`StatefulSet`, `Service`, `Secret`, `ConfigMap`, `Job`) and register `.Owns(...)` in `SetupWithManager`.
- **Idempotency:** Every `Reconcile` loop must be idempotent across repeated invocations and handle `apierrors.IsNotFound(err)` via `client.IgnoreNotFound(err)`.

## 4. Substantive Verification & In-Cluster Deployment (`L5d` + `F10`)
- **Zero Vacuous Passes (`L5d`):**
  - Never pass `-run` to a Ginkgo test suite (it matches zero `It(...)` blocks and exits `0` vacuously); always use `-ginkgo.focus` when filtering Ginkgo specs.
  - Every `go test` run must execute real assertions (`--- PASS:`, `Ran N of M Specs` with `N > 0`, or package-mode `ok <pkg>`).
- **In-Cluster `k3d` Deployment (`F10`):**
  - Build the operator image and import it into `k3d` (`k3d image import <tag> -c <cluster>` or `build_and_load_k3d_image`) before deploying `config/default` so the in-cluster `controller-manager` Pod never hits `ErrImagePull`/`ImagePullBackOff`.
