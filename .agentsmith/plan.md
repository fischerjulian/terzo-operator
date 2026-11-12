---
schema_version: 1
mission_id: terzo-operator
target_repo: terzo-operator
target_branch: main
slices:
- id: slice-1
  title: Terzo E2E Semantic Readiness (Local Terzo Image + Flight SQL / SECONDO Verification)
  status: done
  handoff_id: 001-slice-1-semantic-readiness
  depends_on: null
  workspace_id: wksp-slice-1-a7a0d382
  change_kind: feature
  tag: v0.1.0
  completed_at: '2026-11-12T11:42:58Z'
  barrier_reason: null
- id: slice-2
  title: Terzo Deletion Safety & Quality Gates (PVC Retention Policy, Race Suite,
    Coverage Non-Regression)
  status: pending
  handoff_id: null
  depends_on: slice-1
  workspace_id: null
  change_kind: feature
  tag: null
  completed_at: null
  barrier_reason: null
- id: slice-3
  title: Terzo Backup & Restore CRDs (TerzoBackup / TerzoRestore & Recovery Jobs)
  status: pending
  handoff_id: null
  depends_on: slice-2
  workspace_id: null
  change_kind: feature
  tag: null
  completed_at: null
  barrier_reason: null
---
# Mission Plan
