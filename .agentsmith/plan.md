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
  status: done
  handoff_id: 002-slice-2-deletion-safety-and-gates
  depends_on: slice-1
  workspace_id: wksp-slice-2-e0305199
  change_kind: feature
  tag: v0.2.0
  completed_at: '2026-11-12T14:43:32Z'
  barrier_reason: null
- id: slice-3
  title: Terzo Backup & Restore CRDs (TerzoBackup / TerzoRestore & Recovery Jobs)
  status: done
  handoff_id: 003-slice-3-backup-and-restore-crds
  depends_on: slice-2
  workspace_id: wksp-slice-3-29cf2ac1
  change_kind: feature
  tag: v0.3.0
  completed_at: '2026-11-12T14:56:19Z'
  barrier_reason: null
- id: slice-4
  title: Terzo Operator v0.4.0 Release Readiness (Go 1.26.11 CVE Fix, E2E Backup/Restore,
    Docs & Evidence Bundle)
  status: done
  handoff_id: 004-slice-4-release-readiness-and-e2e
  depends_on: slice-3
  workspace_id: wksp-slice-4-54972832
  change_kind: feature
  tag: v0.4.0
  completed_at: '2026-11-12T15:31:41Z'
  barrier_reason: null
- id: slice-5
  title: Terzo Operator v0.5.0 Lifecycle & Release Closure (Update/Rollback, Secret
    Rotation Hash, Use-Case & Test-Manifest Closure, Release Manifest & Evidence Bundles)
  status: done
  handoff_id: 005-slice-5-lifecycle-and-release-closure
  depends_on: slice-4
  workspace_id: wksp-slice-5-2687df8b
  change_kind: feature
  tag: v0.5.0
  completed_at: '2026-11-12T16:04:28Z'
  barrier_reason: null
- id: slice-6
  title: Terzo Operator v0.5.1 SanityPass Remediation (Keyed Full-Secret HMAC Hash,
    Rollout EffectiveImage Truthfulness, Hermetic verify-release, Honest Upgrade/Supply-Chain
    Claims)
  status: done
  handoff_id: 006-slice-6-sanitypass-remediation
  depends_on: slice-5
  workspace_id: wksp-slice-6-ed65ed2e
  change_kind: bugfix
  tag: v0.5.1
  completed_at: '2026-11-12T18:16:58Z'
  barrier_reason: null
- id: slice-7
  title: Terzo Operator v0.5.2 Secret Metadata Hash & Cache-Safe EffectiveImage Readiness
  status: done
  handoff_id: 007-slice-7-secret-metadata-hash-and-cache-safe-readiness
  depends_on: slice-6
  workspace_id: wksp-slice-7-b9df9de3
  change_kind: bugfix
  tag: v0.5.2
  completed_at: '2026-11-12T21:29:20Z'
  barrier_reason: null
- id: slice-8
  title: Terzo Operator v0.5.3 Hermetic Dockerfile, Clean verify-release, Honest Release
    Manifest & Full Evidence Closure
  status: done
  handoff_id: 008-slice-8-evidence-and-dockerfile-closure
  depends_on: slice-7
  workspace_id: wksp-slice-8-95f6526d
  change_kind: bugfix
  tag: v0.5.3
  completed_at: '2026-11-13T08:08:48Z'
  barrier_reason: null
- id: slice-9
  title: Terzo Operator v0.5.4 Makefile GNU Make 3.81 Errexit Hardening (check-coverage,
    build-installer, verify-generated, verify-release)
  status: done
  handoff_id: 009-slice-9-makefile-errexit-hardening
  depends_on: slice-8
  workspace_id: wksp-slice-9-3969833a
  change_kind: bugfix
  tag: v0.5.4
  completed_at: '2026-11-13T08:17:05Z'
  barrier_reason: null
- id: slice-10
  title: Terzo Operator v0.5.5 Verified Go 1.26.11 Image Digest, Release Manifest
    Sync & Evidence Closure (slice-9..10)
  status: done
  handoff_id: 010-slice-10-verified-image-digest-and-evidence-closure
  depends_on: slice-9
  workspace_id: wksp-slice-10-68d24e4e
  change_kind: bugfix
  tag: v0.5.5
  completed_at: '2026-11-13T10:30:27Z'
  barrier_reason: null
- id: slice-11
  title: Terzo Operator v0.5.6 Evidence Bundle Gate-Verdict Alignment & Host Container
    Build Disclosure (slice-6..11)
  status: done
  handoff_id: 011-slice-11-evidence-gate-verdict-alignment
  depends_on: slice-10
  workspace_id: wksp-slice-11-1559bfa3
  change_kind: bugfix
  tag: v0.5.6
  completed_at: '2026-11-13T10:47:09Z'
  barrier_reason: null
- id: slice-12
  title: Terzo Operator v0.5.7 Evidence Verification-Result Wording, Source-Ref &
    Built-At Timestamp Closure (slice-6..12)
  status: done
  handoff_id: 012-slice-12-evidence-prose-and-timestamp-closure
  depends_on: slice-11
  workspace_id: wksp-slice-12-e9ed68af
  change_kind: bugfix
  tag: v0.5.7
  completed_at: '2026-11-14T15:46:31Z'
  barrier_reason: null
- id: slice-13
  title: Terzo Operator v0.5.8 Evidence Probe-Command Substring & Upgrade-Smoke Skip-Reason
    Alignment (slice-6..13)
  status: done
  handoff_id: 013-slice-13-evidence-probe-and-skip-reason-alignment
  depends_on: slice-12
  workspace_id: wksp-slice-13-da69d573
  change_kind: bugfix
  tag: v0.5.8
  completed_at: '2026-11-14T16:01:08Z'
  barrier_reason: null
- id: slice-14
  title: Terzo Operator v0.5.9 Source-Ref Input Comparison & Evidence Line-Reference
    Closure (slice-12..14)
  status: done
  handoff_id: 014-slice-14-source-ref-input-comparison-and-line-ref-closure
  depends_on: slice-13
  workspace_id: wksp-slice-14-3b5ff6f9
  change_kind: bugfix
  tag: v0.5.9
  completed_at: '2026-11-14T16:16:34Z'
  barrier_reason: null
- id: slice-15
  title: Terzo Operator v0.5.10 Canon Inventory & Documentation Synchronization (.datasmith/*,
    README.md, docs/architecture.md, release-manifest.yaml & evidence/slice-15)
  status: done
  handoff_id: 015-slice-15-canon-inventory-and-docs-sync
  depends_on: slice-14
  workspace_id: wksp-slice-15-e0399f4b
  change_kind: bugfix
  tag: v0.5.10
  completed_at: '2026-11-14T19:27:28Z'
  barrier_reason: null
- id: slice-16
  title: Terzo Operator v0.5.11 CI Workflow Gate Parity (.github/workflows/*) & Complete
    CRD Samples (config/samples/*)
  status: done
  handoff_id: 016-slice-16-ci-workflow-gates-and-crd-samples
  depends_on: slice-15
  workspace_id: wksp-slice-16-e30f1bcb
  change_kind: bugfix
  tag: v0.5.11
  completed_at: '2026-11-14T19:48:39Z'
  barrier_reason: null
- id: slice-17
  title: Terzo Operator v0.6.0 Stop/Start (UC-SSI), Safe Backup Deletion (UC-DBK),
    Engineering Discipline Posture & Full 22-Node Use-Case Tree
  status: done
  handoff_id: 017-slice-17-stop-start-delete-backup-and-engineering-discipline
  depends_on: slice-16
  workspace_id: wksp-slice-17-71252ff9
  change_kind: feature
  tag: v0.6.0
  completed_at: '2026-11-14T20:28:07Z'
  barrier_reason: null
- id: slice-18
  title: Terzo Operator v0.6.1 SSI/DBK Behavioral Remediation, Envtest & Unit Test
    Hardening, Fresh Coverage Gate & Honest Image Provenance Disclosure
  status: done
  handoff_id: 018-slice-18-ssi-dbk-remediation-and-test-hardening
  depends_on: slice-17
  workspace_id: wksp-slice-18-60374d18
  change_kind: bugfix
  tag: v0.6.1
  completed_at: '2026-11-14T20:57:57Z'
  barrier_reason: null
- id: slice-19
  title: Terzo Operator v0.6.2 Verified v0.6.1 Image Digest Pin (sha256:81cf4f15...),
    Release Manifest Sync & Final Evidence Closure
  status: done
  handoff_id: 019-slice-19-verified-v0-6-1-image-digest-and-release-closure
  depends_on: slice-18
  workspace_id: wksp-slice-19-4a9a5500
  change_kind: bugfix
  tag: v0.6.2
  completed_at: '2026-11-14T21:11:57Z'
  barrier_reason: null
- id: slice-20
  title: Terzo Operator v0.6.3 DataSmithOS v0.119.0 Canon Pin Upgrade, Repo-Layout,
    Release Manifest & Conformance Closure
  status: done
  handoff_id: 020-slice-20-datasmithos-v0-119-0-adoption
  depends_on: slice-19
  workspace_id: wksp-slice-20-10944a4b
  change_kind: bugfix
  tag: v0.6.3
  completed_at: '2026-11-15T09:04:09Z'
  barrier_reason: null
- id: slice-21
  title: Terzo Operator v0.6.4 DataSmithOS v0.119.0 SanityPass Remediation (Upstream
    Commit Provenance, DS-24 Decision Log & Waivers, Honest Compliance Record & Pin-Integrity
    Negative Probes)
  status: done
  handoff_id: 021-slice-21-v01190-sanitypass-remediation
  depends_on: slice-20
  workspace_id: wksp-slice-21-c2031d6f
  change_kind: bugfix
  tag: v0.6.4
  completed_at: '2026-11-15T09:37:01Z'
  barrier_reason: null
- id: slice-22
  title: Terzo Operator v0.6.5 DataSmithOS v0.119.0 Final Closure (Committed-Tree
    Conformance Record 2026-11-15-31f4f10, Hardened verify-pin-integrity & verify-release,
    Operand Upstream Base-Image Digest & Provenance Disclosure)
  status: done
  handoff_id: 022-slice-22-v0-6-5-final-closure
  depends_on: slice-21
  workspace_id: wksp-slice-22-1d218f12
  change_kind: bugfix
  tag: v0.6.5
  completed_at: '2026-11-15T10:04:55Z'
  barrier_reason: null
- id: slice-23
  title: Terzo Operator v0.6.6 Conformance Record 31f4f10 Blob Fidelity & verify-pin-integrity
    Build-Metadata / Unprefixed-Pin / Submodule-Path Tightening
  status: done
  handoff_id: 023-slice-23-v0-6-6-conformance-and-pin-tightening
  depends_on: slice-22
  workspace_id: wksp-slice-23-c563c452
  change_kind: bugfix
  tag: v0.6.6
  completed_at: '2026-11-15T10:24:13Z'
  barrier_reason: null
- id: slice-24
  title: Terzo Operator v0.7.0-rc.1 DataSmithOS v0.122.0 Pin Upgrade (DS-29..DS-32),
    Release Manifest v2, Lifecycle Assets, Phase-6 Sync & FU-001 Closure
  status: done
  handoff_id: slice-24__po-to-devctl
  depends_on: slice-23
  workspace_id: local-slice-24
  change_kind: feature
  tag: v0.7.0-rc.1
  completed_at: '2026-12-02T07:50:00Z'
  barrier_reason: null
- id: slice-25
  title: Terzo Operator v0.7.0-rc.1 Fresh Container Builds, Live Kind SRT & E2E,
    Cross-Version Upgrade & Rollback, Live MVCC Backup/Restore Fixes & Hosted
    DataSmithOS v0.122.0 Release Workflow (FU-002 / FU-003 Progress)
  status: done
  handoff_id: slice-25__po-to-devctl
  depends_on: slice-24
  workspace_id: local-slice-25
  change_kind: feature
  tag: v0.7.0-rc.1
  completed_at: '2026-12-02T00:30:00Z'
  barrier_reason: null
- id: slice-26
  title: Shared-Nothing Raft HA (UC-CHA), Elastic Workers, Terzo Studio, Standby
    Off-Cluster DR & PITR (UC-PITR), 4-Node Multi-AZ Chaos E2E, Portable Go
    verify-release & DataSmithOS v0.123.0 Pin Adoption (DS-33..DS-38)
  status: done
  handoff_id: slice-26__po-to-devctl
  depends_on: slice-25
  workspace_id: local-slice-26
  change_kind: feature
  tag: null
  completed_at: '2026-12-03T06:35:00Z'
  barrier_reason: null
- id: slice-27
  title: Full Local DataSmithOS v0.123.0 DS-33..DS-38 Adoption, Schema-v3 v0.8.0-rc.1
    Release Manifest & Dist Parity, Live Two-Cluster DS-33 Recovery Drill, DS-38
    Idempotency & Live v0.7.0-rc.1 <-> v0.8.0-rc.1 Upgrade/Rollback (FU-007)
  status: done
  handoff_id: slice-27__po-to-devctl
  depends_on: slice-26
  workspace_id: local-slice-27
  change_kind: feature
  tag: null
  completed_at: '2026-12-03T08:19:00Z'
  barrier_reason: null
- id: slice-28
  title: First-Class Service Binding (TerzoBinding CRD for UC-CSB & UC-DSB), Instant
    Per-User Revocation in Terzo, Zero-Restart Managed-Users Sync, Live Kind Binding
    E2E & 6/6 Service Round-Trip PASS
  status: done
  handoff_id: slice-28__po-to-devctl
  depends_on: slice-27
  workspace_id: local-slice-28
  change_kind: feature
  tag: null
  completed_at: '2026-12-03T11:30:00Z'
  barrier_reason: null
- id: slice-29
  title: First-Class Scheduled Backups (TerzoBackupSchedule CRD for UC-SBK SBK-1..SBK-9),
    Zero-Dependency Cron/IANA Engine, Freshness & DBK-2 Restore-Safe Retention Pruning,
    Live Online MVCC Backup Staging Fix & Live Kind Scheduled Backup E2E
  status: done
  handoff_id: slice-29__po-to-devctl
  depends_on: slice-28
  workspace_id: local-slice-29
  change_kind: feature
  tag: null
  completed_at: '2026-12-03T13:20:00Z'
  barrier_reason: null
- id: slice-30
  title: Declarative Maintenance Window Management (Terzo.spec.maintenanceWindow for
    UC-MWM MWM-1..MWM-10), DST-Safe Deferral & Audited Security/Emergency Overrides,
    TerzoBackupSchedule Multi-Source Coordination & Live Kind Maintenance E2E
  status: done
  handoff_id: slice-30__po-to-devctl
  depends_on: slice-29
  workspace_id: local-slice-30
  change_kind: feature
  tag: null
  completed_at: '2026-12-03T14:40:00Z'
  barrier_reason: null
- id: slice-31
  title: Declarative Disaster Recovery (Terzo.spec.disasterRecovery for UC-DR DR-1..DR-9),
    DS-24 Lifecycle Policy Defaults Waiver Closure (DL-001..DL-004), Streaming Flag
    Closure & Live Kind DR/DS-24 E2E
  status: done
  handoff_id: slice-31__po-to-devctl
  depends_on: slice-30
  workspace_id: local-slice-31
  change_kind: feature
  tag: null
  completed_at: '2026-12-06T00:57:00Z'
  barrier_reason: null
- id: slice-32
  title: First-Class Fork, Clone & Migration (Terzo.spec.bootstrapFrom for UC-FCM
    FCM-1..FCM-9), Compatibility Guards, Idempotent InitContainer Materialization,
    Approved Cutover Source Suspension & Live Kind Clone/Migration E2E
  status: done
  handoff_id: slice-32__po-to-devctl
  depends_on: slice-31
  workspace_id: local-slice-32
  change_kind: feature
  tag: null
  completed_at: '2026-12-06T01:20:00Z'
  barrier_reason: null
- id: slice-33
  title: Upstream Release Response (UC-URR URR-1..URR-15 Dependency Inventory, Event
    Ledger & Portable Go hack/upstream-watch), Pure-Go Deterministic SPDX-2.3 SBOM
    (hack/gen-sbom -> dist/sbom.spdx.json), Release-Verifier SBOM Enforcement &
    Committed-Tree DataSmithOS v0.123.0 Conformance Re-Review
  status: done
  handoff_id: slice-33__po-to-devctl
  depends_on: slice-32
  workspace_id: local-slice-33
  change_kind: feature
  tag: v0.9.0-rc.1
  completed_at: '2026-12-06T02:36:00Z'
  barrier_reason: null
- id: slice-34
  title: DataSmithOS v0.124.0 Canon Pin Adoption (DS-40..DS-43), hack/verify-release
    DS-41 One-Way Move & DS-43 Plans Validation, URR Ledger Update (FU-009 Closed)
    & Committed-Tree Conformance Re-Review
  status: done
  handoff_id: slice-34__po-to-devctl
  depends_on: slice-33
  workspace_id: local-slice-34
  change_kind: chore
  tag: null
  completed_at: '2026-12-06T03:20:00Z'
  barrier_reason: null
---
# Mission Plan
