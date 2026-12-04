# Spatio-Temporal Streaming, Metrics & Adapter Pod Wiring

This guide describes how to tune real-time spatio-temporal streaming on a `Terzo` custom resource (`spec.streaming`), scrape `terzo_stream_*` Prometheus metrics from the existing HA `/metrics` endpoint, and wire standalone or sidecar ingestion adapters (`terzo-ingest-adsb` and `terzo-ingest-broker`) without embedding C/C++ broker libraries into the `terzo` server binary.

## 1. Configuring `spec.streaming` on `Terzo`

Both standalone and 3-node HA `Terzo` instances accept optional `spec.streaming` flags passed straight through to `terzo --flight`:

```yaml
apiVersion: database.terzo.io/v1alpha1
kind: Terzo
metadata:
  name: airspace-ha
spec:
  image: ghcr.io/fischerjulian/terzo@sha256:...
  usersSecretName: terzo-users
  tlsSecretName: terzo-tls
  highAvailability:
    enabled: true
    replicas: 3
    syncMode: sync
    groupCommitMs: 5
    probePort: 9090
  streaming:
    tier0MaxMB: 1024        # --stream-tier0-max-mb 1024
    compactInterval: "5s"   # --stream-compact-interval 5s
  studio:
    enabled: true
    image: ghcr.io/fischerjulian/terzo-studio@sha256:...
    targetEndpoint: auto    # routes live radar & DoGet subscriptions to <name>-ro Standby!
```

* **`spec.streaming.tier0MaxMB`** (`--stream-tier0-max-mb`): soft Tier-0 in-memory frontline/assembler RAM budget in MiB (`0` leaves Tier 0 unbounded). Exposed as `terzo_stream_tier0_max_mb`.
* **`spec.streaming.compactInterval`** (`--stream-compact-interval`): background Tier-1 `redb` → Tier-2 4D Parquet rolling compaction sweep cadence (positive duration such as `500ms`, `5s`, `1m`, or integer milliseconds).

## 2. Prometheus Scraping (`terzo_stream_*` on `/metrics`)

Every HA data Pod already serves Prometheus text exposition on `http://<pod>:<probePort>/metrics` (`probePort` defaults to `9090`, named container port `probe`). No additional port or sidecar exporter is required.

Alongside `terzo_ha_*` gauges/counters, the `/metrics` endpoint automatically emits:

| Metric | Type | Description |
|---|---|---|
| `terzo_stream_count` | gauge | Active streaming relations registered in Tier 0 |
| `terzo_stream_shadow_overlays` | gauge | Active hot Standby Tier-0 shadow overlays (`1` per stream on Standbys) |
| `terzo_stream_active_entities` | gauge | Live moving entities tracked in Tier-0 frontlines |
| `terzo_stream_tier0_unflushed_chunks` | gauge | Active + sealed Tier-0 chunks awaiting Tier-1 flush |
| `terzo_stream_tier0_buffered_fixes` | gauge | Out-of-order fixes buffered in watermark reorder queues |
| `terzo_stream_late_routed_total` | counter | Post-watermark fixes quarantined to `<stream>_late` |
| `terzo_stream_simplified_dropped_total` | counter | Trajectory vertices dropped by online SED simplification |
| `terzo_stream_subscriptions_active` | gauge | Standing Level-1 continuous subscriptions registered |
| `terzo_stream_subscribers_connected` | gauge | Live streaming `DoGet` / Studio SSE alert subscribers |
| `terzo_stream_alerts_emitted_total` | counter | Total Level-1 push alerts emitted |
| `terzo_stream_tier0_max_mb` | gauge | Configured `--stream-tier0-max-mb` budget |

Example `PodMonitor` scraping all `airspace-ha` Data Pods (Primary + hot Standbys):

```yaml
apiVersion: monitoring.coreos.com/v1
kind: PodMonitor
metadata:
  name: airspace-ha-metrics
spec:
  selector:
    matchLabels:
      app.kubernetes.io/instance: airspace-ha
      app.kubernetes.io/component: data
  podMetricsEndpoints:
    - port: probe
      path: /metrics
      interval: 15s
```

## 3. Wiring External Ingest Adapters (Deployment or Sidecar)

Per Plan 0005 (`ST-D7`), protocol adapters (`terzo-ingest-adsb` for OpenSky/SBS-1/CSV and `terzo-ingest-broker` for pure-Rust NATS/MQTT/HTTP-SSE/NDJSON) run as lightweight independent Pods (or sidecars) feeding Arrow Flight `DoPut` (`grpc+tls://<instance>:50051`) against the Primary Service `<instance>`.

### Standalone `terzo-ingest-broker` Deployment (NATS / MQTT / SSE)

Run as a separate Deployment targeting the operator-managed Primary Flight SQL Service (`airspace-ha`) with a `TerzoBinding`-provisioned credential Secret and the cluster's TLS CA (`tls.crt` only):

```yaml
apiVersion: apps/v1
kind: Deployment
metadata:
  name: airspace-nats-ingest
spec:
  replicas: 1
  selector:
    matchLabels:
      app: airspace-nats-ingest
  template:
    metadata:
      labels:
        app: airspace-nats-ingest
    spec:
      automountServiceAccountToken: false
      securityContext:
        runAsNonRoot: true
        runAsUser: 65532
        runAsGroup: 65532
        seccompProfile:
          type: RuntimeDefault
      containers:
        - name: broker-adapter
          image: ghcr.io/fischerjulian/terzo-ingest-broker@sha256:...
          args:
            - --flight
            - grpc+tls://airspace-ha.default.svc.cluster.local:50051
            - --database
            - AIRSPACE
            - --stream
            - Flights
            - --source
            - nats://nats.messaging.svc:4222
            - --subject
            - adsb.fixes.>
            - --checkpoint
            - /var/lib/checkpoint/nats.json
            - --flush-rows
            - "500"
            - --flush-ms
            - "250"
          env:
            - name: TERZO_USER
              valueFrom:
                secretKeyRef:
                  name: airspace-ingest-binding
                  key: username
            - name: TERZO_PASSWORD
              valueFrom:
                secretKeyRef:
                  name: airspace-ingest-binding
                  key: password
          securityContext:
            allowPrivilegeEscalation: false
            readOnlyRootFilesystem: true
            capabilities:
              drop: ["ALL"]
          volumeMounts:
            - name: checkpoint
              mountPath: /var/lib/checkpoint
            - name: tls-ca
              mountPath: /etc/terzo/tls
              readOnly: true
      volumes:
        - name: checkpoint
          emptyDir: {} # use a small PVC for crash-resumable cursor checkpoints
        - name: tls-ca
          secret:
            secretName: terzo-tls
            items:
              - key: tls.crt
                path: tls.crt
```

### Live ADS-B (`terzo-ingest-adsb`) & Kafka/Redpanda Sidecar Pipe

* **SBS-1 / OpenSky:** swap the image to `terzo-ingest-adsb` with `--source sbs1 --host dump1090:30003` or `--source opensky --bbox ...` targeting `airspace-ha:50051`.
* **Kafka / Redpanda (zero C/C++ deps in Terzo):** pair a thin `rpk topic consume` or `kcat` container in the same Pod writing newline-delimited JSON/GeoJSON over a shared FIFO/pipe into `terzo-ingest-broker --source stdin`.
* **Live Radar Fan-Out:** point `spec.studio.targetEndpoint: auto` (default) so `terzo-studio` connects to the read-only Standby Service `airspace-ha-ro:50051`, serving `frontline()`, unified queries (`x-terzo-min-lsn` RYOW), and live `DoGet` NMAC/geofence alerts straight off the hot Standby Tier-0 shadow without adding read load to the Primary.
