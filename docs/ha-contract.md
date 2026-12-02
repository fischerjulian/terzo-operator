# Terzo High Availability & PITR Behavior Contract (`CHA-11` / `CHA-12`)

* **Applies to:** `terzo-operator` (`v0.7.x+`) managing `terzo` (`Plan 0004`, Phases 7.1–7.6)
* **DataSmithOS Canon:** `v0.123.0` (`UC-CHA` `CHA-1`–`CHA-12`, `UC-PITR` `PITR-1`–`PITR-9`, `chaos-testing-patterns.md`)
* **Architecture Baseline:** Shared-Nothing PVC-based Raft Control Plane (`openraft`) + gRPC mTLS Streaming WAL Data Plane (`Terzo-WAL`) — **zero Object Store in the live HA read/write path** (`HA-D1`). Object Store (`s3://`, `gs://`, `az://`, MinIO) is used strictly for Standby-side off-cluster DR base backups & continuous PITR WAL archiving.

---

## 1. Steady-State Hypothesis (`chaos-testing-patterns.md` Layer 1)

Before and after every fault-injection experiment, a healthy Terzo HA cluster satisfies all four measurable SLIs:

| Signal | Steady-State Target | Where Observed |
|---|---|---|
| **Primary & Role Truth** | Exactly one `role=primary` Pod (`status.primaryPod` non-empty) and `N - 1` ready `role=standby` Pods (`status.standbyPods`) at monotonic `status.epoch >= 1`. | `Terzo.status`, Pod labels `database.terzo.io/role`, `GET /role` |
| **Data-Plane Correctness** | Arrow Flight SQL writes succeed against `svc/<name>:50051` (returning `x-terzo-lsn`); stateless cross-pod reads succeed against `svc/<name>-ro:50051` (with `x-terzo-min-lsn` RYOW visibility). | Real Flight SQL client (`test/e2e/flight_client.go`) |
| **Replication Durability** | In default `syncMode: sync` (`minSyncStandbys: 1`, `synchronousCommit: flush`), `terzo_ha_replication_lag_lsn` converges to `0` and `status.syncDegraded == false`. | `GET /metrics`, `GET /role`, `Terzo.status.syncDegraded` |
| **DR Archive Window (when enabled)** | Standby-only archiving keeps `status.archive.archivedLsn` advancing and `terzo_ha_archive_base_backups_total == 0` on the Primary. | `Terzo.status.archive`, `GET /archive`, `GET /metrics` |

---

## 2. Per-Fault-Class Behavior Contract (`CHA-10` / `CHA-11`)

Every fault class below is exercised deterministically by either the Rust engine chaos suite (`terzo/crates/terzo-ha/tests/ha_chaos.rs`, `phase7_5_pitr.rs`) and/or the Kubernetes cluster E2E suite (`test/e2e/ha_pitr_e2e_test.go`, `make test-e2e-ha`).

| Fault Class | Topology & Mode | Expected RPO | Expected RTO | Consumer-Visible Behavior | Visibility-Under-Fault Signal | Recovery Path |
|---|---|---|---|---|---|---|
| **1. Hard Primary Crash (`SIGKILL` / `pod delete --force`)** | 3-Data (`sync`, `strict`) or 2-Data + 1-Witness (`sync`) | **0** (zero committed writes lost) | **< 3 s** (engine Raft election); **~7–15 s** end-to-end incl. K8s Service relabeling | In-flight writes return transient gRPC error/retryable abort; client reconnects to `svc/<name>` and resumes against new Primary at `epoch + 1`. Standby reads on `svc/<name>-ro` remain available. | `Terzo.status.primaryPod` changes, `status.epoch` increments, `HAPrimaryElected` K8s Event emitted, `terzo_ha_failover_total` increments. | StatefulSet restarts crashed Pod; Pod rejoins automatically as Standby via `RewindCheck` + `StreamWal` (or `StreamBaseSnapshot` if WAL pruned). |
| **2. Asymmetric / Symmetric Network Partition Isolating Primary** | 3-Data (`sync`, `strict`) | **0** (zero split-brain commits) | **< 3 s** (majority elects new Primary at `epoch + 1`) | Partitioned ex-Primary immediately rejects writes with `FAILED_PRECONDITION` (`fenced:`) once Raft quorum lease expires (zero split-brain leakage). Majority serves read/write traffic normally. | Ex-Primary `GET /role` reports `role="fenced"` (`ready=false`, `/readyz` returns `503`), `terzo_ha_fenced_writes_total` increments; operator removes `role=primary` label. | When partition heals, ex-Primary sees higher `epoch`, demotes to Standby, validates timeline via `RewindCheck`, and streams missing WAL frames. |
| **3. Async Partition Divergence (Stale Primary Commits Locally)** | 3-Data (`async`) | Bounded by async lag (`> 0` by design of `async` mode) | **< 3 s** election + automatic rewind on heal | Clients choosing `syncMode: async` trade RPO=0 for minimal write latency; uncommitted-to-majority commits on isolated ex-Primary are discarded upon heal. | `terzo_ha_rewind_total` increments; `terzo_ha_base_snapshot_total` increments if rewind requires snapshot resync. | Automatic `RewindCheck` detects diverging `(epoch, lsn)` and triggers WAL truncation + `StreamBaseSnapshot` convergence (bit-identical to new Primary). |
| **4. Controlled Zero-Downtime Rolling Upgrade (`OnDelete` Switchover)** | 3-Data (`sync`, `strict`) | **0** | **< 1 s** write drain pause during `POST /switchover` | Outdated Standbys recreate one-by-one first while Primary serves traffic; then Primary drains writes, waits for target Standby `applied_lsn >= primary_lsn`, promotes at `epoch + 1`, and recreates old Primary. | `HARollingUpgrade` and `HASwitchover` K8s Events; `status.phase=Progressing` while `upgradeActive`, returning to `Ready` with updated `status.effectiveImage` and `epoch + 1`. | Fully automated by `TerzoReconciler.reconcileHARollingUpgrade`; rollback repeats the exact same switchover sequence to the previous image. |
| **5. Single Standby Loss in `2 Data + 1 Witness`** | 2-Data + 1-Witness (`sync`, `best-effort`) | **0** until `degradeToAsyncAfterMs`; async while degraded | **0 s** (Primary retains Raft quorum with Witness) | Writes block up to `degradeToAsyncAfterMs`, then automatically degrade to `async` so the cluster stays writable during single data-node maintenance; Witness is **never** promoted. | **`Terzo.status.syncDegraded == true`**, `GET /role` reports `sync_degraded: true`, Prometheus `terzo_ha_sync_degraded == 1`. | Returning Standby catches up via `StreamWal` and cluster automatically returns to `sync` (`syncDegraded == false`). |
| **6. Single Standby Loss in `3 Data` (`strict`)** | 3-Data (`sync`, `strict`, `minSyncStandbys: 1`) | **0** | **0 s** (second Standby satisfies `minSyncStandbys: 1`) | Uninterrupted read/write availability; if archiving Standby died, surviving Standby takes over DR WAL archiving automatically with zero LSN gaps. | `status.standbyPods` shrinks from 2 to 1; `terzo_ha_replication_lag_lsn` reflects surviving Standby. | StatefulSet recreates failed Standby; catches up automatically via `StreamWal`. |
| **7. Quorum Loss (2 of 3 Voters Down)** | 3-Data or 2-Data + 1-Witness | **0** (writes refused safely) | Manual/platform restore of >= 1 lost voter | Surviving minority refuses all writes (`fenced:`) to guarantee zero split-brain; local MVCC read-only queries remain inspectable directly on the surviving node if needed. | `GET /readyz` returns `503`, `role="fenced"`, `Terzo.status.phase` leaves `Ready`. | Restoring at least one failed voter restores Raft quorum automatically with zero manual Raft surgery. |
| **8. Standby Archiver Crash During Continuous PITR Archiving** | 3-Data + `spec.backup.archiveStore` | **0** (local WAL retained until archived) | **< 2 s** archiver election takeover | Primary write I/O remains **0 %** impacted (`standbyOnly: true`); surviving Standby discovers latest archived LSN from object store and continues seamlessly. | `GET /archive` on surviving Standby switches `archiving_here: true`; `terzo_ha_archived_lsn` continues advancing. | Automated; `discover_recoverable_window` confirms `has_contiguous_wal: true`, `gaps: []`. |
| **9. Accidental Destructive SQL/DDL or Total Cluster / PVC Loss** | Any instance with `spec.backup.archiveStore` | Bounded by `archiveIntervalMs` (default 5 s) | Base snapshot download + WAL replay | Operator suspends target (`spec.suspended: true`) and creates `TerzoRestore` with `spec.pointInTime` (`targetTime`, `targetLsn`, or `targetLatest`). Unsuspended targets are rejected before touching data. | Unsuspended target surfaces `Reason=InstanceNotSuspended`; out-of-window / WAL-gap / SHA-256 errors fail fast in staging without touching PVC; success surfaces `status.recoveryPoint`, `status.targetDatabase`, `status.restoredFrom`. | Unsuspend instance (`spec.suspended: false`) after PITR Job succeeds; recovered database passes `redb` integrity verification and serves queries at the exact pre-incident LSN/timestamp. |
| **10. Elastic Compute Worker Crash Mid-Query (`darray`)** | Any instance with `spec.workers.replicas >= 2` | **N/A** (stateless compute) | **< 1 s** (in-flight slot re-queued) | Generalized LPT + affinity work-stealing re-assigns failed worker slots onto surviving healthy workers (`dmap`, `dmap2`, `partition`, `collectB`, `areduce`); headless DNS (`PublishNotReadyAddresses: false`) drops unready worker within 15 s TTL. | `Terzo.status.readyWorkers` drops transiently until Deployment replaces the Pod. | Automatic Deployment self-healing + Rendezvous (HRW) hashing limits slot movement to `~1/N`. |

---

## 3. Failure-Domain Distribution Posture (`CHA-12`)

* **Production Clusters (Multi-Node / Multi-AZ):** `TerzoReconciler` enforces member separation across failure domains via PodAntiAffinity on `app.kubernetes.io/instance=<name>` + `database.terzo.io/component=data` (`spec.highAvailability.antiAffinity`) for **both** Data Pods AND the optional Witness Pod (`desiredWitnessStatefulSet`):
  * `soft` (default): `preferredDuringSchedulingIgnoredDuringExecution` across `topology.kubernetes.io/zone` (weight 100) and `kubernetes.io/hostname` (weight 50) so clusters spread across zones/nodes whenever available without stalling single-node dev clusters.
  * `hard`: `requiredDuringSchedulingIgnoredDuringExecution` across `kubernetes.io/hostname` (strict per-node separation; refuses to co-locate any two Data Pods or a Witness Pod with a Data Pod on the same host).
  * `PodDisruptionBudget`: automatically created with `minAvailable: 2` (3-Data) or `minAvailable: 1` (2-Data + 1-Witness) to protect Raft quorum during voluntary node drains.
* **Multi-Node Multi-AZ Kind Verification (`make test-e2e-ha`):** `make test-e2e-ha` provisions a disposable **4-node Multi-AZ Kind cluster** (`test/e2e/kind-ha-multinode.yaml`: `1 control-plane` + `3 workers` labeled `topology.kubernetes.io/zone=zone-a`, `zone-b`, `zone-c`) and enforces `antiAffinity: hard`. Both 3-Data (`ha-e2e-0..2`) and 2-Data + 1-Witness (`wit-e2e-0`, `wit-e2e-1`, `wit-e2e-witness-0`) are asserted to occupy **3 distinct worker nodes and 3 distinct zones**, with node-local PVCs (`WaitForFirstConsumer`), live `iptables` worker-node network partitions, and live `docker stop`/`start` worker-node power-loss + recovery.
* **Honest Constrained-Infrastructure Boundary (`CHA-12`):** While the 4-node Kind topology exercises real multi-node Kubernetes scheduling, distinct worker network namespaces, node-local storage, and full worker-node outages, all 4 Kind node containers still share one physical host VM/kernel (`T0` local venue). Physical cloud hypervisor / AZ power-domain survival, multi-AZ WAN RTT, and 24-hour soak testing require a hosted multi-AZ cloud cluster (`T2` venue).

---

## 4. Architecture Trade-Offs vs. Single-Instance + Auto-Healing

| Dimension | Single-Instance (`highAvailability: nil`) | Shared-Nothing Raft HA (`highAvailability.enabled: true`) |
|---|---|---|
| **Storage Footprint** | 1× PVC | 3× PVC (3-Data) or 2× PVC + 1 GiB Witness PVC (2+1) |
| **Write Latency** | Local `redb` `fsync` (~0.3–1 ms) | +1–3 ms network RTT + standby WAL `fsync` (`sync`, `flush`, `groupCommitMs: 5`) |
| **Failover RTO / RPO** | Pod restart + PVC reattach (30–90 s, RPO=0 if PVC survives; full loss if node disk dies) | **< 3 s** Raft election / ~7–15 s K8s Service convergence, **RPO = 0** even on total node/disk loss |
| **Read Scaling** | Single Pod (or legacy Object-Store stateless replicas) | Horizontal MVCC local-NVMe reads across Standbys (`<name>-ro`) with stateless `tzt1.` tokens & `x-terzo-min-lsn` RYOW |
| **Operational Complexity** | Minimal | Requires odd voter count (3 Data or 2 Data + 1 Witness), inter-Pod mTLS cert lifecycle, and `OnDelete` switchover upgrades |

---

## 5. Known Issues & Residual Unmitigated Failure Modes (`CHA-11`)

The following boundaries are explicitly documented and unmitigated in the current release:

1. **In-Place PITR on Multi-Pod HA Clusters:** `TerzoRestore.spec.pointInTime` currently restores the recovered database onto `data-<instance>-0` while `spec.suspended: true`. After restoring a 3-Pod HA cluster via in-place PITR, stale PVCs on peer ordinals (`data-<instance>-1`, `data-<instance>-2`) should be wiped (or the PITR restored into a fresh side-by-side `Terzo` instance) so peers bootstrap cleanly via `StreamBaseSnapshot` from the recovered epoch rather than carrying pre-incident `.raft/` logs.
2. **Single-Primary Write Throughput Ceiling:** All writes serialize through one Raft-elected Data Primary (`groupCommitMs: 5` coalescing). Horizontal write sharding ("1 Shard = 1 Raft Replica-Set") is deferred to optional Phase 8.
3. **No Continuous Multi-Zone `T2` Soak / Jepsen Active-Mode Runs Yet:** Deterministic fault injection currently runs at `T0` local (Rust `PartitionFilter` + Kind `make test-e2e-ha`). Active-mode Jepsen linearizability verification and 24-hour multi-AZ `T2` soak tests with Toxiproxy latency/jitter injection remain deferred until `T2` CI infrastructure is re-enabled.
4. **External Certificate Issuance:** Inter-Pod HA mTLS (`spec.highAvailability.tlsSecretName`) and client Flight SQL TLS (`spec.tlsSecretName`) rely on externally provisioned Secrets (e.g. cert-manager); `terzo-operator` rotates workloads automatically on Secret changes (`database.terzo.io/secret-hash`) but does not act as a CA.
5. **Clock Skew Sensitivity for `--target-time` PITR:** `--target-time` compares against the Primary's commit `timestamp_ms` recorded in each `WalEntry`. Severe NTP clock jumps backwards on the Primary can make timestamp ordering non-monotonic; operators requiring mathematically strict cutoffs should inspect `terzo pitr-window` and recover by exact `--target-lsn`.

---

## 6. Recorded Local Verification Evidence (`T0` Venue)

* **Engine-Level Fault Injection (`terzo`):**
  * `cargo test -p terzo-ha --test ha_chaos` (6/6 PASS × 3 consecutive runs, 0 flakes): Primary-kill failover **< 3 s** (`RPO = 0`), `PartitionFilter` fencing (`0` split-brain rows), `POST /switchover` (`RPO = 0`), `2 Data + 1 Witness` `BestEffort` degrade/rejoin, `Async` divergence automatic `Rewind` + `BaseSnapshot`, full mTLS.
  * `cargo test -p terzo-ha --test phase7_5_pitr` (2/2 PASS): Standby-only DR archiving (`0` Primary uploads), total 3-PVC wipe + 4D Parquet PITR (`--target-time` & `--target-lsn`), Standby archiver crash failover (`0` LSN gaps).
  * `cargo test -p terzo-flight --test phase7_4_scaling` (3/3 PASS): 3-Node HA cross-pod stateless tokens/tickets/RYOW (~1,542 QPS parallel NVMe reads), TLS worker Parallel `DoGet`, mid-query worker-kill failover.
* **Cluster-Level 4-Node Multi-AZ Kind E2E (`terzo-operator`, `make test-e2e-ha` — 3/3 PASS in 407.43 s on disposable 4-node Kind `v1.33.1` [`1 control-plane + 3 workers` in `zone-a`/`zone-b`/`zone-c`], all 4 nodes cleanly deleted on exit):**
  * **CHA-12 Hard Anti-Affinity Spread (`antiAffinity: hard`):**
    * `ha-e2e` (3-Data): `3` distinct worker nodes & `3` zones (`ha-e2e-0` → `worker`/`zone-a`, `ha-e2e-1` → `worker3`/`zone-c`, `ha-e2e-2` → `worker2`/`zone-b`).
    * `wit-e2e` (2-Data + 1-Witness): `3` distinct worker nodes & `3` zones (`wit-e2e-0` → `worker`/`zone-a`, `wit-e2e-1` → `worker3`/`zone-c`, `wit-e2e-witness-0` → `worker2`/`zone-b`).
  * **3-Pod Full-mTLS HA + 2 Elastic Workers + Standby S3 Archiving Bootstrap:** `~11.9 s` to `Ready` (`3/3` Data Pods, `2/2` Worker Pods, `epoch = 1`, `status.archive.enabled = true`, `terzo_ha_archive_base_backups_total == 0 && terzo_ha_archive_wal_chunks_total == 0` verified live on Primary `GET /metrics`).
  * **Stateless Cross-Pod Arrow Flight SQL over TLS + RYOW:** `tzt1.` Bearer token issued by Primary (`svc/ha-e2e`), accepted statelessly without re-handshake on Standby (`svc/ha-e2e-ro`) with signed `TZTK1:` ticket and `x-terzo-min-lsn` RYOW (`Tracks count == 50`).
  * **Fault Class 1 (Hard Primary Pod Kill, `syncMode=sync`, `RPO=0`):** `26.234 s` end-to-end RTO (`ha-e2e-0` → `ha-e2e-1`, `epoch = 2`, `HAPrimaryElected` event, full `3/3 Ready` convergence, `FailoverMarker == 777` verified via Flight SQL).
  * **Fault Class 2 (Real Worker-Node Network Partition & Split-Brain Fencing via `iptables` on `worker3`, `RPO=0`):** **`5.654 s`** failover RTO (`ha-e2e-1` → `ha-e2e-0`, `epoch = 3`). Live isolated ex-Primary (`ha-e2e-1`) verified `"role":"fenced"` on `GET /role` and **rejected direct Arrow Flight SQL write `let SplitBrainPhantom = 666` with `fenced:`**; surviving 2 zones committed `PartitionMarker = 999`; partition healed back to `3/3 Ready`.
  * **Fault Class 3 (Real Worker-Node / AZ Power-Off via `docker stop`/`start` on `worker`, `RPO=0`):** **`5.976 s`** end-to-end failover RTO (`ha-e2e-0` → `ha-e2e-1`, `epoch = 4`), including live Flight SQL commit `NodeLossMarker = 1337` on the surviving 2 zones while `worker` was completely powered off (bypassing K8s 5-minute Pod eviction). After `docker start`, **`17.467 s`** full node recovery + automatic `StreamWal` catch-up verified via direct Flight SQL RYOW read on `pod/ha-e2e-0` (`NodeLossMarker == 1337`).
  * **Fault Class 4 (Zero-Downtime `OnDelete` Switchover Rolling Upgrade across all 3 worker nodes):** `1m45.924s` (`epoch = 5`, `HARollingUpgrade` + `HASwitchover` events, `RPO = 0`).
  * **Continuous Background Flight SQL Reader Workload (across Pod Kill + Network Partition + Worker-Node Power-Off + Switchover Upgrade):** **`532` successful Arrow Flight SQL TLS reads** (`Tracks count == 50`), **`0` corrupted responses**.
  * **Fault Class 5 (Live S3 Point-in-Time Recovery, `UC-PITR`, `terzo restore-pitr --target-time`):** `InstanceNotSuspended` guard rejected non-suspended target (`Phase=Failed`, `Reason=InstanceNotSuspended`), followed by **`33.28 s`** live S3 PITR Job recovery after `spec.suspended=true`; unsuspended recovered instance verified via Flight SQL TLS (`Tracks == 50`, `GoodSentinel == 2026`, `100 %` recovery after destructive `delete`).
  * **Fault Class 6 (`2 Data + 1 Witness`, `BestEffort` across 3 zones):** Standby zone (`worker3`, `wit-e2e-1`) isolated → live write `DegradedWrite = 42` succeeded while **`Terzo.status.syncDegraded == true`** → healed back to `sync` (`syncDegraded != true`) → Primary-Kill failover **`28.864 s`** RTO to surviving Data Pod (`Witness` never promoted, `DegradedWrite == 42` preserved).
* **Two-Cluster Kind `DS-33` Cluster-Loss Recovery Drill, `DS-38` Idempotency, Live 6-Step SRT & Live `v0.7.0-rc.1` ↔ `v0.8.0-rc.1` Upgrade/Rollback (`make test-e2e-cluster-loss` — 1/1 PASS in `355.48 s`, all disposable clusters & external S3 container cleanly deleted):**
  * **External Off-Cluster Survivor:** Standalone `terzo-drill-s3` container on the Docker `kind` network outside Kubernetes (`s3://terzo-drill/cluster-loss`, `object-store`).
  * **Cluster A (`terzo-drill-a`):** Clean `dist/lifecycle.sh install` (`v0.8.0-rc.1`), `DS-38 Q-J` idempotent second-run `install` and `upgrade` (`Pod UID da4b92e6-6680-45c9-8635-dd1c3d6a9832`, unchanged), live 6-step `service-round-trip` (`urn:sha256:0e49a6aa97a6cbc5a624d4d1a9949bfadf2356e125047f97910de67516052884:service-round-trip.json`), Flight SQL TLS writes (`ClusterLossSentinel = 424242`, `Tracks = 75`), `TerzoBackup.spec.objectStore` (`terzo dr-backup` staged read-only via `/tmp/dr-snap`), and store-alone listing via `terzo pitr-window --json` (`backup_count: 1`, `bkp_1796249465679_e0_lsn000000000000_1`).
  * **Loss Step:** Complete destruction of Cluster A (`kind delete cluster --name terzo-drill-a` in `939 ms`); only `object-store` survived.
  * **Cluster B (`terzo-drill-b`) Recovery:** Brand-new Kind `v1.33.1` cluster installed via published `dist/lifecycle.sh install`, platform-owned `Terzo` spec and Secrets (`drill-tls`, `drill-users`, `drill-s3-creds`) adopted unchanged, restored strictly via `TerzoRestore.spec.pointInTime` (`targetLatest: true`, zero Cluster A objects), verified over Flight SQL TLS in **`2m21.091s`** (`ClusterLossSentinel == 424242`, `Tracks == 75`, **`consumer_changes = 0`**).
  * **Live Operator Upgrade & Rollback (`DS-32` / `DS-38`):** Installed `v0.7.0-rc.1` from retained assets → verified `v0.8.0-rc.1 lifecycle.sh install` refuses naming `upgrade` without mutating cluster → upgraded `v0.7.0-rc.1` → `v0.8.0-rc.1` + idempotent second-run `upgrade` (`Pod UID b64ee7d7-9ca8-4d43-bd73-54f77e2b9692`, unchanged) → rolled back `v0.8.0-rc.1` → `v0.7.0-rc.1` strictly via `v0.7.0-rc.1`'s own `lifecycle.sh rollback` (`rollback_tested: true`).

---

## List Restorable Backups

Per DataSmithOS `v0.123.0` (`DS-33`, `recovery.listing.kind: documented-listing`), an operator can enumerate every restorable base backup, WAL chunk, and contiguous PITR time/LSN window directly from the surviving off-cluster object store without any Kubernetes cluster or prior `TerzoBackup` object:

```sh
AWS_ACCESS_KEY_ID="<key>" \
AWS_SECRET_ACCESS_KEY="<secret>" \
terzo pitr-window \
  --archive-store "s3://<bucket>/<prefix>" \
  --db "<DATABASE_NAME>" \
  --endpoint "<s3-endpoint-url>" \
  --region "<region>" \
  --json
```

For plaintext/local S3-compatible endpoints (e.g., MinIO or local drill stores), add `--allow-http`. The JSON output lists `backups[]` (`backup_id`, `epoch`, `lsn`, `data_redb_sha256_hex`, `data_redb_bytes`), `wal_chunks[]`, `earliest_timestamp_rfc3339`, `latest_timestamp_rfc3339`, `has_contiguous_wal`, and `gaps[]`.

To restore into a fresh Kubernetes cluster after complete cluster loss without referencing any object from the lost cluster:

1. Install `terzo-operator` from its verified release assets (`./dist/lifecycle.sh install ...`).
2. Restore platform-owned Secrets (`spec.tlsSecretName`, `spec.usersSecretName`, `spec.highAvailability.tlsSecretName`, and the `DS-38` `s3-object-store` Secret carrying `AWS_ACCESS_KEY_ID` and `AWS_SECRET_ACCESS_KEY`) and the `Terzo` custom resource from Git / platform secret storage (all five `recovery.beyond_data` items have `source: platform`, requiring zero consumer changes).
3. Suspend the fresh target `Terzo` instance (`spec.suspended: true`), apply a `TerzoRestore` CR with `spec.pointInTime` (`databaseName`, `archiveStore`, and one of `targetTime`, `targetLsn`, or `targetLatest: true`), wait for `status.phase == Succeeded`, and resume (`spec.suspended: false`).
