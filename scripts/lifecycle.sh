#!/bin/sh
# DataSmithOS v0.123.0 (DS-31 / DS-32 / DS-35 / DS-38) kind: lifecycle entry point for terzo-operator.
#
# Invocation (the whole interface — no product-specific flags or env vars):
#   <assets>/lifecycle.sh <verb> \
#     --kubeconfig <file> --context <name> --assets <dir> --out <dir> \
#     [--infrastructure <file>]
#
# Supported verbs:
#   install | upgrade | rollback | uninstall | health | diagnostics | service-round-trip
#
# Host tools required: POSIX sh, kubectl, cosign (and openssl 1.1+ for service-round-trip).
set -eu

VERB=""
KUBECONFIG_FILE=""
CONTEXT_NAME=""
ASSETS_DIR=""
OUT_DIR=""
INFRA_FILE=""
INVOCATION_CMD="$0"

fail() {
  printf 'lifecycle.sh ERROR: %s\n' "$1" >&2
  exit 1
}

if [ "$#" -lt 1 ]; then
  fail "missing lifecycle verb (expected: install|upgrade|rollback|uninstall|health|diagnostics|service-round-trip)"
fi

VERB="$1"
shift
case "$VERB" in
  install|upgrade|rollback|uninstall|health|diagnostics|service-round-trip) ;;
  *) fail "unsupported lifecycle verb: $VERB" ;;
esac

INVOCATION_CMD="$INVOCATION_CMD $VERB"

while [ "$#" -gt 0 ]; do
  case "$1" in
    --kubeconfig)
      [ "$#" -ge 2 ] || fail "--kubeconfig requires a file argument"
      KUBECONFIG_FILE="$2"
      INVOCATION_CMD="$INVOCATION_CMD --kubeconfig $2"
      shift 2
      ;;
    --context)
      [ "$#" -ge 2 ] || fail "--context requires a context name"
      CONTEXT_NAME="$2"
      INVOCATION_CMD="$INVOCATION_CMD --context $2"
      shift 2
      ;;
    --assets)
      [ "$#" -ge 2 ] || fail "--assets requires a directory path"
      ASSETS_DIR="$2"
      INVOCATION_CMD="$INVOCATION_CMD --assets $2"
      shift 2
      ;;
    --out)
      [ "$#" -ge 2 ] || fail "--out requires a directory path"
      OUT_DIR="$2"
      INVOCATION_CMD="$INVOCATION_CMD --out $2"
      shift 2
      ;;
    --infrastructure)
      [ "$#" -ge 2 ] || fail "--infrastructure requires a file path"
      INFRA_FILE="$2"
      INVOCATION_CMD="$INVOCATION_CMD --infrastructure $2"
      shift 2
      ;;
    *)
      fail "unexpected argument (DS-31 prohibits product-specific flags): $1"
      ;;
  esac
done

[ -n "$KUBECONFIG_FILE" ] || fail "missing required --kubeconfig <file>"
[ -n "$CONTEXT_NAME" ] || fail "missing required --context <name>"
[ -n "$ASSETS_DIR" ] || fail "missing required --assets <dir>"
[ -n "$OUT_DIR" ] || fail "missing required --out <dir>"
[ -f "$KUBECONFIG_FILE" ] || fail "kubeconfig file not found: $KUBECONFIG_FILE"
[ -d "$ASSETS_DIR" ] || fail "assets directory not found: $ASSETS_DIR"

mkdir -p "$OUT_DIR"
LOG_FILE="$OUT_DIR/$VERB.log"
: > "$LOG_FILE"

log() {
  printf '[%s] [%s] %s\n' "$(date -u +%Y-%m-%dT%H:%M:%SZ)" "$VERB" "$1" >> "$LOG_FILE"
}

kctl() {
  kubectl --kubeconfig "$KUBECONFIG_FILE" --context "$CONTEXT_NAME" "$@"
}

sha256_file() {
  if command -v sha256sum >/dev/null 2>&1; then
    sha256sum "$1" | awk '{print "sha256:" $1}'
  elif command -v shasum >/dev/null 2>&1; then
    shasum -a 256 "$1" | awk '{print "sha256:" $1}'
  else
    fail "neither sha256sum nor shasum found on PATH"
  fi
}

# Validate optional --infrastructure file (installation_infrastructure v1, DS-35 Q-A/Q-F) without logging secrets.
validate_infrastructure() {
  [ -n "$INFRA_FILE" ] || return 0
  [ -f "$INFRA_FILE" ] || fail "infrastructure file not found: $INFRA_FILE"
  grep -Eq '^[[:space:]]*kind:[[:space:]]*installation_infrastructure([[:space:]]|$)' "$INFRA_FILE" \
    || fail "infrastructure file must declare kind: installation_infrastructure"
  grep -Eq '^[[:space:]]*version:[[:space:]]*1([[:space:]]|$)' "$INFRA_FILE" \
    || fail "infrastructure file must declare version: 1"

  # DS-35 Q-A: Kubernetes Secret references must use secret://<namespace>/<name> (never bare names).
  _bad_sec="$(awk '
    /^[[:space:]]*(credential_ref|ca_secret):[[:space:]]*/ {
      val = $0
      sub(/^[[:space:]]*(credential_ref|ca_secret):[[:space:]]*/, "", val)
      gsub(/^["'\'']|["'\'']$/, "", val)
      sub(/[[:space:]]*$/, "", val)
      if (val != "" && val !~ /^secret:\/\/[a-z0-9-]+\/[a-z0-9._-]+$/) {
        print val
        exit
      }
    }
  ' "$INFRA_FILE")"
  if [ -n "$_bad_sec" ]; then
    fail "DS-35 Q-A violation: Secret reference must use secret://<namespace>/<name> (got $_bad_sec)"
  fi

  # DS-35 Q-F: Reject configuration values when release-manifest.yaml declares configuration_points: [].
  _manifest="$ASSETS_DIR/release-manifest.yaml"
  if [ -f "$_manifest" ] && grep -Eq '^configuration_points:[[:space:]]*\[\][[:space:]]*$' "$_manifest"; then
    _has_cfg="$(awk '
      /^configuration:[[:space:]]*$/ { in_cfg = 1; next }
      /^configuration:[[:space:]]*\{[[:space:]]*\}[[:space:]]*$/ { next }
      /^configuration:[[:space:]]*[^#[:space:]]/ { print "yes"; exit }
      /^[A-Za-z_][A-Za-z0-9_-]*:/ { in_cfg = 0; next }
      in_cfg && /^[[:space:]]+[A-Za-z0-9_.-]+:/ { print "yes"; exit }
    ' "$INFRA_FILE")"
    if [ -n "$_has_cfg" ]; then
      fail "DS-35 Q-F violation: infrastructure file passed configuration values but release declares configuration_points: []"
    fi
  fi
  log "validated installation_infrastructure v1 file: $INFRA_FILE"
}

# DS-35 Q-H: Refuse unpublished candidate manifests carrying UNPUBLISHED_CANDIDATE: or omitting kind: evidence.
verify_manifest_not_candidate() {
  _manifest="$ASSETS_DIR/release-manifest.yaml"
  [ -f "$_manifest" ] || fail "missing release-manifest.yaml in --assets ($ASSETS_DIR)"
  if grep -Fq "UNPUBLISHED_CANDIDATE:" "$_manifest"; then
    fail "DS-35 Q-H refusal: release-manifest.yaml carries UNPUBLISHED_CANDIDATE: marker"
  fi
  _has_ev="$(awk '
    /^artifacts:/ { in_art = 1; next }
    /^[A-Za-z_][A-Za-z0-9_-]*:/ { in_art = 0; next }
    in_art && /^[[:space:]]*-[[:space:]]*kind:[[:space:]]*["'\'']?evidence["'\'']?([[:space:]]|$)/ { print "yes"; exit }
  ' "$_manifest")"
  if [ -z "$_has_ev" ]; then
    fail "DS-35 Q-H refusal: release-manifest.yaml omits a kind: evidence artifact"
  fi
}

# Extract release.tag from release-manifest.yaml.
manifest_release_tag() {
  _manifest="$1"
  awk '
    /^release:/ { in_rel = 1; next }
    /^[A-Za-z_][A-Za-z0-9_-]*:/ { in_rel = 0; next }
    in_rel && /^[[:space:]]*tag:[[:space:]]*/ {
      val = $0
      sub(/^[[:space:]]*tag:[[:space:]]*/, "", val)
      gsub(/^["'\'']|["'\'']$/, "", val)
      sub(/[[:space:]]*$/, "", val)
      print val
      exit
    }
  ' "$_manifest"
}

# Extract newline-separated tags from upgrade.from in release-manifest.yaml.
manifest_upgrade_from() {
  _manifest="$1"
  awk '
    /^upgrade:/ { in_upg = 1; in_from = 0; next }
    /^[A-Za-z_][A-Za-z0-9_-]*:/ { in_upg = 0; in_from = 0; next }
    in_upg && /^[[:space:]]*from:[[:space:]]*\[/ {
      val = $0
      sub(/^[[:space:]]*from:[[:space:]]*\[/, "", val)
      sub(/\].*$/, "", val)
      n = split(val, parts, ",")
      for (i = 1; i <= n; i++) {
        gsub(/^[[:space:]"'\'']+|[[:space:]"'\'']+$/, "", parts[i])
        if (parts[i] != "") print parts[i]
      }
      in_from = 0
      next
    }
    in_upg && /^[[:space:]]*from:[[:space:]]*$/ { in_from = 1; next }
    in_upg && in_from && /^[[:space:]]*-[[:space:]]*/ {
      val = $0
      sub(/^[[:space:]]*-[[:space:]]*/, "", val)
      gsub(/^["'\'']|["'\'']$/, "", val)
      sub(/[[:space:]]*$/, "", val)
      if (val != "") print val
      next
    }
    in_upg && in_from && /^[[:space:]]*[A-Za-z_]/ { in_from = 0 }
  ' "$_manifest"
}

# Extract a field for a given artifact ref from release-manifest.yaml using pure POSIX awk.
manifest_artifact_field() {
  _manifest="$1"
  _target_ref="$2"
  _field="$3"
  awk -v target="$_target_ref" -v field="$_field" '
    /^artifacts:/ { in_section = 1; matched = 0; next }
    /^[A-Za-z_][A-Za-z0-9_-]*:/ { in_section = 0; matched = 0; next }
    in_section && /^[[:space:]]*-[[:space:]]*kind:/ { matched = 0; next }
    in_section && /^[[:space:]]*ref:[[:space:]]*/ {
      val = $0
      sub(/^[[:space:]]*ref:[[:space:]]*/, "", val)
      gsub(/^["'\'']|["'\'']$/, "", val)
      sub(/[[:space:]]*$/, "", val)
      matched = (val == target)
      next
    }
    in_section && matched && $0 ~ "^[[:space:]]*" field ":[[:space:]]*" {
      val = $0
      sub("^[[:space:]]*" field ":[[:space:]]*", "", val)
      gsub(/^["'\'']|["'\'']$/, "", val)
      sub(/[[:space:]]*$/, "", val)
      print val
      exit
    }
  ' "$_manifest"
}

# Extract operand image ref + digest from release-manifest.yaml components[name=terzo].
manifest_operand_image() {
  _manifest="$1"
  awk '
    /^components:/ { in_comp = 1; is_terzo = 0; next }
    /^[A-Za-z_][A-Za-z0-9_-]*:/ { in_comp = 0; is_terzo = 0; next }
    in_comp && /^[[:space:]]*-[[:space:]]*name:[[:space:]]*["'\'']?terzo["'\'']?([[:space:]]|$)/ { is_terzo = 1; next }
    in_comp && /^[[:space:]]*-[[:space:]]*name:/ { is_terzo = 0; next }
    in_comp && is_terzo && /^[[:space:]]*digest:[[:space:]]*["'\'']?sha256:/ {
      val = $0
      sub(/^[[:space:]]*digest:[[:space:]]*/, "", val)
      gsub(/^["'\'']|["'\'']$/, "", val)
      sub(/[[:space:]]*$/, "", val)
      print "ghcr.io/fischerjulian/terzo@" val
      exit
    }
  ' "$_manifest"
}

# Offline verification of a listed release asset inside --assets (DS-31 / DS-32 / R-135).
verify_asset_offline() {
  _ref="$1"
  _manifest="$ASSETS_DIR/release-manifest.yaml"
  _file="$ASSETS_DIR/$_ref"
  [ -f "$_manifest" ] || fail "missing release-manifest.yaml in --assets ($ASSETS_DIR)"
  [ -f "$_file" ] || fail "missing required asset $_ref in --assets ($ASSETS_DIR)"

  _expected_digest="$(manifest_artifact_field "$_manifest" "$_ref" "digest")"
  [ -n "$_expected_digest" ] || fail "asset $_ref is not listed with a digest in release-manifest.yaml"
  _actual_digest="$(sha256_file "$_file")"
  if [ "$_actual_digest" != "$_expected_digest" ]; then
    fail "digest mismatch for $_ref: expected $_expected_digest, got $_actual_digest"
  fi
  log "verified digest of $_ref ($_actual_digest)"

  _bundle="$ASSETS_DIR/$_ref.sigstore.json"
  if [ -f "$_bundle" ]; then
    command -v cosign >/dev/null 2>&1 || fail "cosign required to verify $_ref.sigstore.json offline"
    _identity="$(manifest_artifact_field "$_manifest" "$_ref" "identity")"
    _issuer="$(manifest_artifact_field "$_manifest" "$_ref" "issuer")"
    [ -n "$_identity" ] || fail "missing signature.identity for $_ref in release-manifest.yaml"
    [ -n "$_issuer" ] || fail "missing signature.issuer for $_ref in release-manifest.yaml"
    cosign verify-blob \
      --bundle "$_bundle" \
      --certificate-identity "$_identity" \
      --certificate-oidc-issuer "$_issuer" \
      "$_file" >> "$LOG_FILE" 2>&1 || fail "offline cosign verification failed for $_ref"
    log "verified offline cosign bundle $_ref.sigstore.json"
  else
    log "note: $_ref.sigstore.json absent (unsealed local candidate asset; digest verified)"
  fi
}

# DS-38 Q-J: Detect installed release from the live cluster (never from an input).
# Prints "none", "<tag>", or "foreign".
detect_installed_release() {
  _target_tag="$1"
  _pin_file="$ASSETS_DIR/image-pin.terzo-operator.txt"
  _dep_info="$(kctl -n terzo-operator-system get deployment terzo-operator-controller-manager \
    -o jsonpath='{.metadata.annotations.database\.terzo\.io/release-tag}|{.spec.template.spec.containers[0].image}' 2>>"$LOG_FILE" || true)"
  if [ -z "$_dep_info" ] || [ "$_dep_info" = "|" ]; then
    printf 'none'
    return 0
  fi
  _ann_tag="$(printf '%s' "$_dep_info" | awk -F'|' '{print $1}')"
  _cur_img="$(printf '%s' "$_dep_info" | awk -F'|' '{print $2}')"
  if [ -n "$_ann_tag" ]; then
    printf '%s' "$_ann_tag"
    return 0
  fi
  _cur_digest="$(printf '%s' "$_cur_img" | sed -n 's/.*\(sha256:[a-f0-9]\{64\}\).*/\1/p')"
  if [ -n "$_cur_digest" ] && [ -f "$_pin_file" ] && grep -Fq "$_cur_digest" "$_pin_file"; then
    printf '%s' "$_target_tag"
    return 0
  fi
  # Recognize published predecessor releases that predate the DS-38 release-tag annotation
  # strictly from their pinned image digests in cluster state (never from a CLI input).
  case "$_cur_digest" in
    sha256:a5a8657f28a0e0fae7395d68d1a911a912027fa47dca53c7a7f7a16b38079118|sha256:639de2865880f4e3d8b6ff56445a9461c4c895ac8e3deb2d04d66c15ce996f6d)
      printf 'v0.7.0-rc.1'
      return 0
      ;;
  esac
  printf 'foreign'
}

tag_in_upgrade_from() {
  _needle="$1"
  _from_list="$2"
  [ -n "$_needle" ] || return 1
  printf '%s\n' "$_from_list" | grep -Fxq "$_needle"
}

# Verify the running Ready controller pod image digest against image-pin.terzo-operator.txt (DS-32).
verify_controller_pod_digest() {
  _pin_file="$ASSETS_DIR/image-pin.terzo-operator.txt"
  verify_asset_offline "image-pin.terzo-operator.txt"
  _pods="$(kctl -n terzo-operator-system get pods -l control-plane=controller-manager \
    -o jsonpath='{range .items[*]}{.metadata.deletionTimestamp}|{.status.phase}|{.status.containerStatuses[0].ready}|{.status.containerStatuses[0].imageID}{"\n"}{end}' 2>>"$LOG_FILE" || true)"
  _pod_img_id="$(printf '%s\n' "$_pods" | awk -F'|' '$1 == "" && $2 == "Running" && $3 == "true" && $4 != "" {print $4; exit}')"
  if [ -z "$_pod_img_id" ]; then
    _pod_img_id="$(printf '%s\n' "$_pods" | awk -F'|' '$4 != "" {print $4; exit}')"
  fi
  if [ -z "$_pod_img_id" ]; then
    log "warning: controller pod imageID not yet populated"
    return 0
  fi
  _pod_digest="$(printf '%s' "$_pod_img_id" | sed -n 's/.*\(sha256:[a-f0-9]\{64\}\).*/\1/p')"
  if [ -n "$_pod_digest" ] && grep -Fq "$_pod_digest" "$_pin_file"; then
    log "verified controller pod digest $_pod_digest against image-pin.terzo-operator.txt"
  else
    fail "controller pod imageID ($_pod_img_id) does not match any digest in image-pin.terzo-operator.txt"
  fi
}

apply_and_wait_operator() {
  _target_tag="$1"
  verify_asset_offline "install.yaml"
  kctl apply -f "$ASSETS_DIR/install.yaml" >> "$LOG_FILE" 2>&1 \
    || fail "kubectl apply -f $ASSETS_DIR/install.yaml failed"
  if [ -n "$_target_tag" ]; then
    kctl -n terzo-operator-system annotate deployment/terzo-operator-controller-manager \
      "database.terzo.io/release-tag=$_target_tag" --overwrite >> "$LOG_FILE" 2>&1 \
      || fail "failed to record installed release-tag annotation $_target_tag"
  fi
  kctl -n terzo-operator-system rollout status deployment/terzo-operator-controller-manager \
    --timeout=180s >> "$LOG_FILE" 2>&1 \
    || fail "terzo-operator-controller-manager did not become ready"
  verify_controller_pod_digest
}

validate_infrastructure

case "$VERB" in
  install)
    verify_manifest_not_candidate
    _target_tag="$(manifest_release_tag "$ASSETS_DIR/release-manifest.yaml")"
    _from_list="$(manifest_upgrade_from "$ASSETS_DIR/release-manifest.yaml")"
    _installed="$(detect_installed_release "$_target_tag")"
    log "install check: installed=$_installed target=$_target_tag"
    if [ "$_installed" = "none" ]; then
      log "installing terzo-operator $_target_tag from verified --assets"
      apply_and_wait_operator "$_target_tag"
    elif [ "$_installed" = "$_target_tag" ]; then
      log "converging idempotent install at installed release $_target_tag (DS-38 Q-J)"
      apply_and_wait_operator "$_target_tag"
    elif tag_in_upgrade_from "$_installed" "$_from_list"; then
      fail "DS-38 Q-J refusal: release $_installed is already installed (listed in upgrade.from); use upgrade instead of install"
    else
      fail "DS-38 Q-J refusal: unrecognized or foreign installation ($_installed) found; refusing install"
    fi
    log "install completed successfully"
    ;;

  upgrade)
    verify_manifest_not_candidate
    _target_tag="$(manifest_release_tag "$ASSETS_DIR/release-manifest.yaml")"
    _from_list="$(manifest_upgrade_from "$ASSETS_DIR/release-manifest.yaml")"
    _installed="$(detect_installed_release "$_target_tag")"
    log "upgrade check: installed=$_installed target=$_target_tag"
    if [ "$_installed" = "none" ]; then
      fail "DS-38 Q-J refusal: terzo-operator is not installed; use install instead of upgrade"
    elif [ "$_installed" = "$_target_tag" ]; then
      log "reconciling idempotent upgrade at installed release $_target_tag (DS-38 Q-J)"
      apply_and_wait_operator "$_target_tag"
    elif tag_in_upgrade_from "$_installed" "$_from_list"; then
      log "upgrading terzo-operator from $_installed to $_target_tag using verified --assets"
      apply_and_wait_operator "$_target_tag"
    else
      fail "DS-38 Q-J refusal: installed release $_installed is not listed in upgrade.from; refusing upgrade"
    fi
    log "upgrade completed successfully"
    ;;

  rollback)
    # DS-32: rollback runs the target release's own entry point from its retained, verified --assets.
    verify_manifest_not_candidate
    _target_tag="$(manifest_release_tag "$ASSETS_DIR/release-manifest.yaml")"
    log "rolling back terzo-operator to $_target_tag using this release's verified --assets"
    apply_and_wait_operator "$_target_tag"
    log "rollback completed successfully"
    ;;

  uninstall)
    verify_manifest_not_candidate
    verify_asset_offline "install.yaml"
    _live="$(kctl get terzo --all-namespaces --no-headers 2>>"$LOG_FILE" || true)"
    if [ -n "$_live" ]; then
      log "refusing uninstall while Terzo instances still exist:"
      printf '%s\n' "$_live" >> "$LOG_FILE"
      fail "cannot uninstall terzo-operator while Terzo instances remain; delete instances first"
    fi
    kctl delete --ignore-not-found=true -f "$ASSETS_DIR/install.yaml" >> "$LOG_FILE" 2>&1 \
      || fail "kubectl delete failed"
    log "uninstall completed successfully"
    ;;

  health)
    kctl -n terzo-operator-system get deployment terzo-operator-controller-manager >> "$LOG_FILE" 2>&1 \
      || fail "controller deployment missing"
    _avail="$(kctl -n terzo-operator-system get deployment terzo-operator-controller-manager \
      -o jsonpath='{.status.availableReplicas}' 2>>"$LOG_FILE" || true)"
    [ "${_avail:-0}" -ge 1 ] || fail "controller deployment has 0 available replicas"
    kctl get terzo,terzobackup,terzorestore,terzobinding --all-namespaces >> "$LOG_FILE" 2>&1 || true
    _degraded="$(kctl get terzo --all-namespaces -o jsonpath='{range .items[*]}{.metadata.namespace}/{.metadata.name}={.status.phase}{"\n"}{end}' 2>>"$LOG_FILE" || true)"
    if printf '%s\n' "$_degraded" | grep -q '=Degraded$'; then
      fail "one or more Terzo instances report Phase=Degraded"
    fi
    log "health check passed (availableReplicas=$_avail)"
    ;;

  diagnostics)
    log "collecting controller and custom-resource diagnostics (no Secret values)"
    kctl -n terzo-operator-system describe deployment/terzo-operator-controller-manager >> "$LOG_FILE" 2>&1 || true
    kctl -n terzo-operator-system get pods -o wide >> "$LOG_FILE" 2>&1 || true
    kctl -n terzo-operator-system logs deployment/terzo-operator-controller-manager --tail=200 >> "$LOG_FILE" 2>&1 || true
    kctl describe terzo,terzobackup,terzorestore,terzobinding --all-namespaces >> "$LOG_FILE" 2>&1 || true
    log "diagnostics collected"
    ;;

  service-round-trip)
    # DS-29 / DS-31: native 6-step Service Round-Trip writing <out>/service-round-trip.json.
    verify_manifest_not_candidate
    verify_asset_offline "install.yaml"
    _operand_img="$(manifest_operand_image "$ASSETS_DIR/release-manifest.yaml")"
    [ -n "$_operand_img" ] || fail "missing components[name=terzo].digest in release-manifest.yaml"

    SRT_NS="terzo-srt-$$"
    SRT_JSON="$OUT_DIR/service-round-trip.json"
    STEP_INST="NOT_RUN"
    STEP_BIND="NOT_RUN"
    STEP_RW="NOT_RUN"
    STEP_BKP="NOT_RUN"
    STEP_RST="NOT_RUN"
    STEP_CLN="NOT_RUN"
    SRT_RC=0

    log "starting native service-round-trip in namespace $SRT_NS with operand $_operand_img"

    # Step 1: instance-ready (with ephemeral SAN-enabled TLS + users Secrets so Flight SQL serves grpc+tls:// on 0.0.0.0)
    _srt_tmp="$(mktemp -d)"
    cat > "$_srt_tmp/san.cnf" <<EOF
[req]
distinguished_name = dn
x509_extensions = v3_ext
prompt = no
[dn]
CN = srt-db.$SRT_NS.svc
[v3_ext]
subjectAltName = DNS:srt-db.$SRT_NS.svc,DNS:srt-db
EOF
    if kctl create namespace "$SRT_NS" >> "$LOG_FILE" 2>&1 \
      && openssl req -x509 -newkey ec -pkeyopt ec_paramgen_curve:prime256v1 -nodes \
        -keyout "$_srt_tmp/tls.key" -out "$_srt_tmp/tls.crt" \
        -days 1 -config "$_srt_tmp/san.cnf" >> "$LOG_FILE" 2>&1 \
      && kctl -n "$SRT_NS" create secret tls srt-tls \
        --cert="$_srt_tmp/tls.crt" --key="$_srt_tmp/tls.key" >> "$LOG_FILE" 2>&1 \
      && kctl -n "$SRT_NS" create secret generic srt-users \
        --from-literal='users.txt=alice:$argon2id$v=19$m=19456,t=2,p=1$PGRd9Ce4T0FAibCYfF9Q/A$XLzCCs8Gt1djKjxkktS3WdhHkIZknUexO2fvBOm7FCo:all' >> "$LOG_FILE" 2>&1 \
      && kctl -n "$SRT_NS" apply -f - >> "$LOG_FILE" 2>&1 <<EOF
apiVersion: database.terzo.io/v1alpha1
kind: Terzo
metadata:
  name: srt-db
spec:
  image: $_operand_img
  imagePullPolicy: IfNotPresent
  usersSecretName: srt-users
  tlsSecretName: srt-tls
  storage:
    size: 1Gi
    retentionPolicy: Delete
EOF
    then
      if kctl -n "$SRT_NS" wait --for=condition=Available=true terzo/srt-db --timeout=180s >> "$LOG_FILE" 2>&1; then
        STEP_INST="PASS"
      else
        STEP_INST="FAIL"; SRT_RC=1
      fi
    else
      STEP_INST="FAIL"; SRT_RC=1
    fi
    rm -rf "$_srt_tmp"

    # Step 2: binding-use (UC-CSB: create TerzoBinding, wait for live backend-verified Available=True,
    # check servicebinding.io Secret keys without printing any Secret value)
    if [ "$STEP_INST" = "PASS" ]; then
      if kctl -n "$SRT_NS" apply -f - >> "$LOG_FILE" 2>&1 <<EOF
apiVersion: database.terzo.io/v1alpha1
kind: TerzoBinding
metadata:
  name: srt-bind-1
spec:
  instanceName: srt-db
  role: read-write
  database: srtdb
EOF
      then
        if kctl -n "$SRT_NS" wait --for=condition=Available=true terzobinding/srt-bind-1 --timeout=120s >> "$LOG_FILE" 2>&1; then
          _bind_status="$(kctl -n "$SRT_NS" get terzobinding srt-bind-1 \
            -o jsonpath='{.status.backendGranted}|{.status.published}|{.status.binding.name}' 2>>"$LOG_FILE" || true)"
          _bind_keys="$(kctl -n "$SRT_NS" get secret srt-bind-1-binding \
            -o go-template='{{range $k, $_ := .data}}{{$k}} {{end}}' 2>>"$LOG_FILE" || true)"
          log "binding-use status=$_bind_status keys=[$_bind_keys]"
          case "$_bind_status" in
            "true|true|srt-bind-1-binding")
              if printf ' %s ' "$_bind_keys" | grep -Fq ' username ' \
                && printf ' %s ' "$_bind_keys" | grep -Fq ' password ' \
                && printf ' %s ' "$_bind_keys" | grep -Fq ' uri ' \
                && printf ' %s ' "$_bind_keys" | grep -Fq ' ca.crt '; then
                STEP_BIND="PASS"
              else
                STEP_BIND="FAIL"; SRT_RC=1
              fi ;;
            *)
              STEP_BIND="FAIL"; SRT_RC=1 ;;
          esac
        else
          STEP_BIND="FAIL"; SRT_RC=1
        fi
      else
        STEP_BIND="FAIL"; SRT_RC=1
      fi
    fi

    # Step 3: data-read-write
    if [ "$STEP_INST" = "PASS" ]; then
      _out="$(kctl -n "$SRT_NS" exec statefulset/srt-db -- \
        terzo --db-dir /var/lib/terzo -q --list \
        -c 'create database srtdb' \
        -c 'let answer = 40 + 2' \
        -c 'query answer' \
        -c 'close database' 2>>"$LOG_FILE" || true)"
      printf '%s\n' "$_out" >> "$LOG_FILE"
      if printf '%s\n' "$_out" | grep -Fq '(int 42)'; then
        STEP_RW="PASS"
      else
        STEP_RW="FAIL"; SRT_RC=1
      fi
    fi

    # Step 4: backup
    if [ "$STEP_RW" = "PASS" ]; then
      if kctl -n "$SRT_NS" apply -f - >> "$LOG_FILE" 2>&1 <<EOF
apiVersion: v1
kind: PersistentVolumeClaim
metadata:
  name: srt-backups
spec:
  accessModes: ["ReadWriteOnce"]
  resources:
    requests:
      storage: 1Gi
---
apiVersion: database.terzo.io/v1alpha1
kind: TerzoBackup
metadata:
  name: srt-backup-1
spec:
  instanceName: srt-db
  storageClaimName: srt-backups
  deletionPolicy: Delete
EOF
      then
        if kctl -n "$SRT_NS" wait --for=jsonpath='{.status.phase}'=Succeeded terzobackup/srt-backup-1 --timeout=300s >> "$LOG_FILE" 2>&1; then
          STEP_BKP="PASS"
        else
          STEP_BKP="FAIL"; SRT_RC=1
        fi
      else
        STEP_BKP="FAIL"; SRT_RC=1
      fi
    fi

    # Step 5: restore (deliberate test-data loss + restore + query verification)
    if [ "$STEP_BKP" = "PASS" ]; then
      if kctl -n "$SRT_NS" exec statefulset/srt-db -- \
        terzo --db-dir /var/lib/terzo -q -c 'delete database srtdb' >> "$LOG_FILE" 2>&1 \
        && kctl -n "$SRT_NS" apply -f - >> "$LOG_FILE" 2>&1 <<EOF
apiVersion: database.terzo.io/v1alpha1
kind: TerzoRestore
metadata:
  name: srt-restore-1
spec:
  instanceName: srt-db
  backupName: srt-backup-1
EOF
      then
        if kctl -n "$SRT_NS" wait --for=jsonpath='{.status.phase}'=Succeeded terzorestore/srt-restore-1 --timeout=300s >> "$LOG_FILE" 2>&1; then
          _rst_out="$(kctl -n "$SRT_NS" exec statefulset/srt-db -- \
            terzo --db-dir /var/lib/terzo -q --list \
            -c 'open database srtdb' \
            -c 'query answer' \
            -c 'close database' 2>>"$LOG_FILE" || true)"
          printf '%s\n' "$_rst_out" >> "$LOG_FILE"
          if printf '%s\n' "$_rst_out" | grep -Fq '(int 42)'; then
            STEP_RST="PASS"
          else
            STEP_RST="FAIL"; SRT_RC=1
          fi
        else
          STEP_RST="FAIL"; SRT_RC=1
        fi
      else
        STEP_RST="FAIL"; SRT_RC=1
      fi
    fi

    # Step 6: cleanup (unbind TerzoBinding first so DSB-3/DSB-6 live revocation runs before deleting Terzo)
    if kctl -n "$SRT_NS" delete terzobinding/srt-bind-1 --ignore-not-found=true --wait=true >> "$LOG_FILE" 2>&1 \
      && kctl -n "$SRT_NS" delete terzorestore/srt-restore-1 terzobackup/srt-backup-1 terzo/srt-db --ignore-not-found=true --wait=true >> "$LOG_FILE" 2>&1 \
      && kctl delete namespace "$SRT_NS" --ignore-not-found=true --wait=true >> "$LOG_FILE" 2>&1; then
      STEP_CLN="PASS"
    else
      STEP_CLN="FAIL"; SRT_RC=1
    fi

    # Write <out>/service-round-trip.json in schemas/execution/evidence-bundle.yaml installation.srt shape.
    # Log completion BEFORE hashing $LOG_FILE so the digest inside service-round-trip.json matches the final file byte-for-byte.
    log "finalizing $SRT_JSON (exit=$SRT_RC)"
    _log_digest="$(sha256_file "$LOG_FILE")"
    cat > "$SRT_JSON" <<EOF
{
  "suite_id": "service-round-trip",
  "command": "$INVOCATION_CMD",
  "evidence_ref": "service-round-trip.log#$_log_digest",
  "steps": [
    {
      "step": "instance-ready",
      "capability_ref": "terzo.create",
      "result": "$STEP_INST",
      "evidence_ref": "service-round-trip.log#$_log_digest"
    },
    {
      "step": "binding-use",
      "capability_ref": "terzo.create-binding",
      "result": "$STEP_BIND",
      "evidence_ref": "service-round-trip.log#$_log_digest"
    },
    {
      "step": "data-read-write",
      "capability_ref": "terzo.create.semantic-readiness",
      "result": "$STEP_RW",
      "evidence_ref": "service-round-trip.log#$_log_digest"
    },
    {
      "step": "backup",
      "capability_ref": "terzo.backup",
      "result": "$STEP_BKP",
      "evidence_ref": "service-round-trip.log#$_log_digest"
    },
    {
      "step": "restore",
      "capability_ref": "terzo.restore",
      "result": "$STEP_RST",
      "evidence_ref": "service-round-trip.log#$_log_digest"
    },
    {
      "step": "cleanup",
      "capability_ref": "terzo.delete",
      "result": "$STEP_CLN",
      "evidence_ref": "service-round-trip.log#$_log_digest"
    }
  ]
}
EOF
    exit "$SRT_RC"
    ;;
esac
