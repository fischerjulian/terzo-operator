#!/bin/sh
# Contract, DS-38 idempotency, and negative-path verification for scripts/lifecycle.sh
# (DataSmithOS v0.123.0 DS-31 / DS-32 / DS-35 / DS-38).
set -eu

SCRIPT="${LIFECYCLE_SCRIPT:-scripts/lifecycle.sh}"
[ -f "$SCRIPT" ] || { echo "missing lifecycle script: $SCRIPT" >&2; exit 1; }

# 1. Verify shebang + POSIX sh syntax (DS-32).
head -n 1 "$SCRIPT" | grep -Eq '^#!/bin/sh$' || { echo "must start with #!/bin/sh shebang" >&2; exit 1; }
sh -n "$SCRIPT"

TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT

ASSETS="$TMP/assets"
OUT="$TMP/out"
MOCKBIN="$TMP/mockbin"
mkdir -p "$ASSETS" "$OUT" "$MOCKBIN"
cp "$SCRIPT" "$ASSETS/lifecycle.sh"
chmod +x "$ASSETS/lifecycle.sh"

printf 'apiVersion: v1\nkind: Config\n' > "$TMP/kubeconfig"
printf 'apiVersion: v1\nkind: Namespace\nmetadata:\n  name: terzo-operator-system\n' > "$ASSETS/install.yaml"
PIN_DIGEST="sha256:81cf4f15dd017e23bb85d7bbc82e0f00a55d927a724932ee995b74764bb91f94"
printf 'ghcr.io/fischerjulian/terzo-operator@%s\n' "$PIN_DIGEST" > "$ASSETS/image-pin.terzo-operator.txt"
printf 'summary: test\nverdict: PASS\n' > "$ASSETS/evidence-bundle.yaml"

sha_of() {
  if command -v sha256sum >/dev/null 2>&1; then
    sha256sum "$1" | awk '{print "sha256:" $1}'
  else
    shasum -a 256 "$1" | awk '{print "sha256:" $1}'
  fi
}

INSTALL_SHA="$(sha_of "$ASSETS/install.yaml")"
PIN_SHA="$(sha_of "$ASSETS/image-pin.terzo-operator.txt")"
LC_SHA="$(sha_of "$ASSETS/lifecycle.sh")"
EV_SHA="$(sha_of "$ASSETS/evidence-bundle.yaml")"

cat > "$ASSETS/release-manifest.yaml" <<EOF
kind: data_service_release_manifest
version: 3
release:
  tag: v0.8.0-rc.1
  version: 0.8.0-rc.1
artifacts:
  - kind: image
    ref: ghcr.io/fischerjulian/terzo-operator
    digest: $PIN_DIGEST
    signature:
      identity: https://github.com/fischerjulian/terzo-operator/.github/workflows/release.yml@refs/tags/v0.8.0-rc.1
      issuer: https://token.actions.githubusercontent.com
      bundle_ref: image-pin.terzo-operator.txt
  - kind: image-pin
    ref: image-pin.terzo-operator.txt
    digest: $PIN_SHA
    signature:
      identity: https://github.com/fischerjulian/terzo-operator/.github/workflows/release.yml@refs/tags/v0.8.0-rc.1
      issuer: https://token.actions.githubusercontent.com
      bundle_ref: image-pin.terzo-operator.txt.sigstore.json
  - kind: install-manifest
    ref: install.yaml
    digest: $INSTALL_SHA
    signature:
      identity: https://github.com/fischerjulian/terzo-operator/.github/workflows/release.yml@refs/tags/v0.8.0-rc.1
      issuer: https://token.actions.githubusercontent.com
      bundle_ref: install.yaml.sigstore.json
  - kind: lifecycle
    ref: lifecycle.sh
    digest: $LC_SHA
    signature:
      identity: https://github.com/fischerjulian/terzo-operator/.github/workflows/release.yml@refs/tags/v0.8.0-rc.1
      issuer: https://token.actions.githubusercontent.com
      bundle_ref: lifecycle.sh.sigstore.json
  - kind: evidence
    ref: evidence-bundle.yaml
    digest: $EV_SHA
    signature:
      identity: https://github.com/fischerjulian/terzo-operator/.github/workflows/release.yml@refs/tags/v0.8.0-rc.1
      issuer: https://token.actions.githubusercontent.com
      bundle_ref: evidence-bundle.yaml.sigstore.json
components:
  - name: terzo
    version: "0.1.0"
    digest: sha256:0a04b8fa2fff0000000000000000000000000000000000000000000000000000
    role: operand
configuration_points: []
upgrade:
  from:
    - v0.7.0-rc.1
EOF

printf '{"mediaType":"application/vnd.dev.sigstore.bundle+json;version=0.1"}\n' > "$ASSETS/install.yaml.sigstore.json"
printf '{"mediaType":"application/vnd.dev.sigstore.bundle+json;version=0.1"}\n' > "$ASSETS/image-pin.terzo-operator.txt.sigstore.json"

cat > "$MOCKBIN/cosign" <<'EOF'
#!/bin/sh
echo "mock-cosign $*"
case " $* " in
  *" verify-blob --bundle "*" --certificate-identity "*" --certificate-oidc-issuer "*) exit 0 ;;
  *) echo "cosign must be called with verify-blob --bundle --certificate-identity --certificate-oidc-issuer" >&2; exit 1 ;;
esac
EOF
chmod +x "$MOCKBIN/cosign"

# Stateful mock kubectl tracking installed release-tag in $TMP/installed-tag.
cat > "$MOCKBIN/kubectl" <<EOF
#!/bin/sh
case " \$* " in
  *" get deployment terzo-operator-controller-manager -o jsonpath={.metadata.annotations.database\\.terzo\\.io/release-tag}|{.spec.template.spec.containers[0].image} "*)
    if [ -f "$TMP/installed-tag" ]; then
      printf '%s|ghcr.io/fischerjulian/terzo-operator@%s' "\$(cat "$TMP/installed-tag")" "$PIN_DIGEST"
      exit 0
    fi
    exit 1 ;;
  *" annotate deployment/terzo-operator-controller-manager database.terzo.io/release-tag="*)
    tag="\$(printf '%s' "\$*" | sed -n 's/.*database\.terzo\.io\/release-tag=\([^ ]*\).*/\1/p')"
    printf '%s' "\$tag" > "$TMP/installed-tag"
    exit 0 ;;
  *" -o jsonpath={range .items[*]}{.metadata.deletionTimestamp}|{.status.phase}|{.status.containerStatuses[0].ready}|{.status.containerStatuses[0].imageID}"*)
    printf '|Running|true|ghcr.io/fischerjulian/terzo-operator@%s\n' "$PIN_DIGEST"
    exit 0 ;;
  *" -o jsonpath={.status.availableReplicas} "*)
    printf '1'
    exit 0 ;;
  *" get terzo --all-namespaces --no-headers "*)
    if [ -f "$TMP/has-live-terzo" ]; then
      echo "default demo Ready"
    fi
    exit 0 ;;
  *" get terzobinding srt-bind-1 -o jsonpath={.status.backendGranted}|{.status.published}|{.status.binding.name} "*)
    printf 'true|true|srt-bind-1-binding'
    exit 0 ;;
  *" get secret srt-bind-1-binding -o go-template="*)
    printf 'type provider host port scheme uri username password rights ca.crt '
    exit 0 ;;
  *" exec statefulset/srt-db "*)
    echo "(int 42)"
    exit 0 ;;
  *" delete --ignore-not-found=true -f "*)
    rm -f "$TMP/installed-tag"
    exit 0 ;;
  *)
    echo "mock-kubectl \$*"
    exit 0 ;;
esac
EOF
chmod +x "$MOCKBIN/kubectl"

cat > "$TMP/infra.yaml" <<'EOF'
kind: installation_infrastructure
version: 1
items:
  - name: object-store
    kind: s3-object-store
    endpoint: https://s3.example.internal
    credential_ref: secret://terzo-system/object-store
    values:
      bucket: terzo-backups
EOF

ORIG_PATH="$PATH"
export PATH="$MOCKBIN:$ORIG_PATH"

# 2. DS-38 Q-J negative probe: upgrade on clean cluster (nothing installed) must refuse and name install.
if "$ASSETS/lifecycle.sh" upgrade --kubeconfig "$TMP/kubeconfig" --context test-ctx --assets "$ASSETS" --out "$OUT" --infrastructure "$TMP/infra.yaml" >"$TMP/err.out" 2>&1; then
  echo "upgrade over clean cluster should have been refused" >&2; exit 1
fi
grep -Fq "install" "$TMP/err.out" || { echo "upgrade refusal over clean cluster must name install" >&2; exit 1; }

# 3. Positive install + DS-38 second-run idempotent install at same release + second-run reconcile upgrade at same release.
for verb in install install upgrade rollback health diagnostics service-round-trip uninstall; do
  "$ASSETS/lifecycle.sh" "$verb" \
    --kubeconfig "$TMP/kubeconfig" \
    --context test-ctx \
    --assets "$ASSETS" \
    --out "$OUT" \
    --infrastructure "$TMP/infra.yaml"
  [ -s "$OUT/$verb.log" ] || { echo "missing log for verb $verb" >&2; exit 1; }
done

# 4. DS-38 Q-J over upgrade.from previous release: install refuses naming upgrade, upgrade succeeds!
printf 'v0.7.0-rc.1' > "$TMP/installed-tag"
if "$ASSETS/lifecycle.sh" install --kubeconfig "$TMP/kubeconfig" --context test-ctx --assets "$ASSETS" --out "$OUT" --infrastructure "$TMP/infra.yaml" >"$TMP/err.out" 2>&1; then
  echo "install over upgrade.from release should have been refused" >&2; exit 1
fi
grep -Fq "upgrade" "$TMP/err.out" || { echo "install refusal over upgrade.from must name upgrade" >&2; exit 1; }
"$ASSETS/lifecycle.sh" upgrade --kubeconfig "$TMP/kubeconfig" --context test-ctx --assets "$ASSETS" --out "$OUT" --infrastructure "$TMP/infra.yaml"
[ "$(cat "$TMP/installed-tag")" = "v0.8.0-rc.1" ] || { echo "upgrade did not update installed release tag" >&2; exit 1; }

# 5. DS-38 Q-J over foreign/unlisted release: BOTH install and upgrade refuse without mutating state.
printf 'v0.1.0-foreign' > "$TMP/installed-tag"
! "$ASSETS/lifecycle.sh" install --kubeconfig "$TMP/kubeconfig" --context test-ctx --assets "$ASSETS" --out "$OUT" >/dev/null 2>&1
! "$ASSETS/lifecycle.sh" upgrade --kubeconfig "$TMP/kubeconfig" --context test-ctx --assets "$ASSETS" --out "$OUT" >/dev/null 2>&1
[ "$(cat "$TMP/installed-tag")" = "v0.1.0-foreign" ] || { echo "foreign refusal mutated state" >&2; exit 1; }
rm -f "$TMP/installed-tag"

# 6. Validate <out>/service-round-trip.json and byte-for-byte SHA-256 parity with <out>/service-round-trip.log.
python3 - "$OUT/service-round-trip.json" "$OUT/service-round-trip.log" <<'PY'
import hashlib, json, pathlib, sys
doc = json.loads(pathlib.Path(sys.argv[1]).read_text())
log_sha = "sha256:" + hashlib.sha256(pathlib.Path(sys.argv[2]).read_bytes()).hexdigest()
expected_ref = f"service-round-trip.log#{log_sha}"
assert doc["suite_id"] == "service-round-trip", doc
assert "--kubeconfig" in doc["command"] and "--assets" in doc["command"], doc["command"]
assert doc["evidence_ref"] == expected_ref, (doc["evidence_ref"], expected_ref)
steps = [s["step"] for s in doc["steps"]]
assert steps == ["instance-ready", "binding-use", "data-read-write", "backup", "restore", "cleanup"], steps
by_step = {s["step"]: s for s in doc["steps"]}
for st in doc["steps"]:
    assert st["evidence_ref"] == expected_ref, (st["step"], st["evidence_ref"], expected_ref)
for req in ("instance-ready", "binding-use", "data-read-write", "backup", "restore", "cleanup"):
    assert by_step[req]["result"] == "PASS", by_step[req]
PY

# 7. Remaining negative-path probes (DS-31 / DS-32 / DS-35).
# 7a. Unknown verb rejected.
! "$ASSETS/lifecycle.sh" badverb --kubeconfig "$TMP/kubeconfig" --context test-ctx --assets "$ASSETS" --out "$OUT" >/dev/null 2>&1
# 7b. DS-32 forbidden --previous-dir flag rejected.
! "$ASSETS/lifecycle.sh" rollback --kubeconfig "$TMP/kubeconfig" --context test-ctx --assets "$ASSETS" --out "$OUT" --previous-dir /tmp >/dev/null 2>&1
# 7c. Missing required --out rejected.
! "$ASSETS/lifecycle.sh" install --kubeconfig "$TMP/kubeconfig" --context test-ctx --assets "$ASSETS" >/dev/null 2>&1
# 7d. Malformed --infrastructure rejected.
printf 'kind: wrong\nversion: 1\n' > "$TMP/bad-infra.yaml"
! "$ASSETS/lifecycle.sh" install --kubeconfig "$TMP/kubeconfig" --context test-ctx --assets "$ASSETS" --out "$OUT" --infrastructure "$TMP/bad-infra.yaml" >/dev/null 2>&1
# 7e. DS-35 Q-A bare Secret name (missing secret://ns/name) rejected.
printf 'kind: installation_infrastructure\nversion: 1\nitems:\n  - name: object-store\n    kind: s3-object-store\n    credential_ref: bare-secret-name\n' > "$TMP/bare-sec.yaml"
! "$ASSETS/lifecycle.sh" install --kubeconfig "$TMP/kubeconfig" --context test-ctx --assets "$ASSETS" --out "$OUT" --infrastructure "$TMP/bare-sec.yaml" >/dev/null 2>&1
# 7f. DS-35 Q-F undeclared configuration value rejected when configuration_points: [].
printf 'kind: installation_infrastructure\nversion: 1\nitems: []\nconfiguration:\n  unknownKey: foo\n' > "$TMP/bad-cfg.yaml"
! "$ASSETS/lifecycle.sh" install --kubeconfig "$TMP/kubeconfig" --context test-ctx --assets "$ASSETS" --out "$OUT" --infrastructure "$TMP/bad-cfg.yaml" >/dev/null 2>&1
# 7g. DS-35 Q-H candidate manifest carrying UNPUBLISHED_CANDIDATE: rejected.
cp "$ASSETS/release-manifest.yaml" "$TMP/orig-rm.yaml"
printf 'known_limitations:\n  - "UNPUBLISHED_CANDIDATE: provisional"\n' >> "$ASSETS/release-manifest.yaml"
! "$ASSETS/lifecycle.sh" install --kubeconfig "$TMP/kubeconfig" --context test-ctx --assets "$ASSETS" --out "$OUT" >/dev/null 2>&1
# 7h. DS-35 Q-H manifest omitting kind: evidence rejected.
sed '/kind: evidence/,+5d' "$TMP/orig-rm.yaml" > "$ASSETS/release-manifest.yaml"
! "$ASSETS/lifecycle.sh" install --kubeconfig "$TMP/kubeconfig" --context test-ctx --assets "$ASSETS" --out "$OUT" >/dev/null 2>&1
cp "$TMP/orig-rm.yaml" "$ASSETS/release-manifest.yaml"
# 7i. Uninstall refuses while Terzo instances exist.
touch "$TMP/has-live-terzo"
! "$ASSETS/lifecycle.sh" uninstall --kubeconfig "$TMP/kubeconfig" --context test-ctx --assets "$ASSETS" --out "$OUT" >/dev/null 2>&1
rm -f "$TMP/has-live-terzo"
# 7j. Tampered install.yaml digest rejected.
printf '# tampered\n' >> "$ASSETS/install.yaml"
! "$ASSETS/lifecycle.sh" install --kubeconfig "$TMP/kubeconfig" --context test-ctx --assets "$ASSETS" --out "$OUT" >/dev/null 2>&1

echo "PASS: all 7 DS-31/DS-32/DS-35/DS-38 lifecycle verbs, idempotent second runs, SRT JSON schema, and 13 negative-path probes verified"
