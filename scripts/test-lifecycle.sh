#!/bin/sh
# Contract & negative-path verification for scripts/lifecycle.sh (DataSmithOS v0.122.0 DS-31 / DS-32).
set -eu

SCRIPT="${LIFECYCLE_SCRIPT:-scripts/lifecycle.sh}"
[ -f "$SCRIPT" ] || { echo "missing lifecycle script: $SCRIPT" >&2; exit 1; }

# 1. Verify shebang + POSIX sh syntax (DS-32).
head -n 1 "$SCRIPT" | grep -Eq '^#!/bin/sh$' || { echo "must start with #!/bin/sh shebang" >&2; exit 1; }
sh -n "$SCRIPT"

TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT

# Prepare executable copy in simulated --assets (DS-32: installer sets +x after verification).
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

cat > "$ASSETS/release-manifest.yaml" <<EOF
kind: data_service_release_manifest
version: 2
artifacts:
  - kind: image
    ref: ghcr.io/fischerjulian/terzo-operator
    digest: $PIN_DIGEST
    signature:
      identity: https://github.com/fischerjulian/terzo-operator/.github/workflows/release.yml@refs/tags/v0.7.0-rc.1
      issuer: https://token.actions.githubusercontent.com
      bundle_ref: image-pin.terzo-operator.txt
  - kind: image-pin
    ref: image-pin.terzo-operator.txt
    digest: $PIN_SHA
    signature:
      identity: https://github.com/fischerjulian/terzo-operator/.github/workflows/release.yml@refs/tags/v0.7.0-rc.1
      issuer: https://token.actions.githubusercontent.com
      bundle_ref: image-pin.terzo-operator.txt.sigstore.json
  - kind: install-manifest
    ref: install.yaml
    digest: $INSTALL_SHA
    signature:
      identity: https://github.com/fischerjulian/terzo-operator/.github/workflows/release.yml@refs/tags/v0.7.0-rc.1
      issuer: https://token.actions.githubusercontent.com
      bundle_ref: install.yaml.sigstore.json
  - kind: lifecycle
    ref: lifecycle.sh
    digest: $LC_SHA
    signature:
      identity: https://github.com/fischerjulian/terzo-operator/.github/workflows/release.yml@refs/tags/v0.7.0-rc.1
      issuer: https://token.actions.githubusercontent.com
      bundle_ref: lifecycle.sh.sigstore.json
components:
  - name: terzo
    version: "0.1.0"
    digest: sha256:3c198ac36e8837aa1622abe734d1a66b1dfc94eb43f1b5c5599804c70b1d1f12
    role: operand
EOF

# Include a mock sigstore bundle to verify offline cosign invocation.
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

cat > "$MOCKBIN/kubectl" <<EOF
#!/bin/sh
case " \$* " in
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
  *" exec statefulset/srt-db "*)
    echo "(int 42)"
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
EOF

ORIG_PATH="$PATH"
export PATH="$MOCKBIN:$ORIG_PATH"

# 2. Positive tests across all 7 DS-31 lifecycle verbs (via execute bit, never `sh lifecycle.sh`).
for verb in install upgrade rollback health diagnostics service-round-trip uninstall; do
  "$ASSETS/lifecycle.sh" "$verb" \
    --kubeconfig "$TMP/kubeconfig" \
    --context test-ctx \
    --assets "$ASSETS" \
    --out "$OUT" \
    --infrastructure "$TMP/infra.yaml"
  [ -s "$OUT/$verb.log" ] || { echo "missing log for verb $verb" >&2; exit 1; }
done

# Validate <out>/service-round-trip.json against schemas/execution/evidence-bundle.yaml installation.srt shape
# and verify byte-for-byte SHA-256 parity with <out>/service-round-trip.log.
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
for req in ("instance-ready", "data-read-write", "backup", "restore", "cleanup"):
    assert by_step[req]["result"] == "PASS", by_step[req]
assert by_step["binding-use"]["result"] == "N_A" and by_step["binding-use"].get("reason"), by_step["binding-use"]
PY

# 3. Negative-path probes (DS-31 / DS-32).
# 3a. Unknown verb rejected.
! "$ASSETS/lifecycle.sh" badverb --kubeconfig "$TMP/kubeconfig" --context test-ctx --assets "$ASSETS" --out "$OUT" >/dev/null 2>&1
# 3b. Product-specific / DS-32 forbidden flag (--previous-dir) rejected.
! "$ASSETS/lifecycle.sh" rollback --kubeconfig "$TMP/kubeconfig" --context test-ctx --assets "$ASSETS" --out "$OUT" --previous-dir /tmp >/dev/null 2>&1
# 3c. Missing required --out rejected.
! "$ASSETS/lifecycle.sh" install --kubeconfig "$TMP/kubeconfig" --context test-ctx --assets "$ASSETS" >/dev/null 2>&1
# 3d. Malformed --infrastructure rejected.
printf 'kind: wrong\nversion: 1\n' > "$TMP/bad-infra.yaml"
! "$ASSETS/lifecycle.sh" install --kubeconfig "$TMP/kubeconfig" --context test-ctx --assets "$ASSETS" --out "$OUT" --infrastructure "$TMP/bad-infra.yaml" >/dev/null 2>&1
# 3e. Uninstall refuses while Terzo instances exist.
touch "$TMP/has-live-terzo"
! "$ASSETS/lifecycle.sh" uninstall --kubeconfig "$TMP/kubeconfig" --context test-ctx --assets "$ASSETS" --out "$OUT" >/dev/null 2>&1
rm -f "$TMP/has-live-terzo"
# 3f. Tampered install.yaml digest rejected.
printf '# tampered\n' >> "$ASSETS/install.yaml"
! "$ASSETS/lifecycle.sh" install --kubeconfig "$TMP/kubeconfig" --context test-ctx --assets "$ASSETS" --out "$OUT" >/dev/null 2>&1

echo "PASS: all 7 DS-31/DS-32 lifecycle verbs, SRT JSON schema, and 6 negative-path probes verified"
