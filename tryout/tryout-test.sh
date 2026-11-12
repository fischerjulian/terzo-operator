#!/usr/bin/env bash
set -euo pipefail

context_name="kind-terzo-operator-tryout"
cluster_name="terzo-operator-tryout"
namespace="terzo-tryout"

if [[ -z "${TERZO_IMAGE:-}" ]]; then
  echo "SKIP: set TERZO_IMAGE to a digest-pinned image containing the terzo executable"
  exit 0
fi

test "$(kubectl config current-context)" = "${context_name}" || {
  echo "refusing to test: current context is not ${context_name}" >&2
  exit 1
}

if docker image inspect "${TERZO_IMAGE}" >/dev/null 2>&1; then
  kind load docker-image "${TERZO_IMAGE}" --name "${cluster_name}"
fi

kubectl --context "${context_name}" create namespace "${namespace}" --dry-run=client -o yaml |
  kubectl --context "${context_name}" apply -f -

tmp_dir="$(mktemp -d)"
trap 'rm -rf "${tmp_dir}"' EXIT
openssl req -x509 -newkey ec -pkeyopt ec_paramgen_curve:prime256v1 -nodes \
  -keyout "${tmp_dir}/tls.key" -out "${tmp_dir}/tls.crt" \
  -days 1 -subj "/CN=tryout.${namespace}.svc" >/dev/null 2>&1

kubectl --context "${context_name}" -n "${namespace}" create secret tls tryout-tls \
  --cert="${tmp_dir}/tls.crt" --key="${tmp_dir}/tls.key" --dry-run=client -o yaml |
  kubectl --context "${context_name}" -n "${namespace}" apply -f -

kubectl --context "${context_name}" -n "${namespace}" create secret generic tryout-users \
  --from-literal='users.txt=alice:$argon2id$v=19$m=19456,t=2,p=1$PGRd9Ce4T0FAibCYfF9Q/A$XLzCCs8Gt1djKjxkktS3WdhHkIZknUexO2fvBOm7FCo:all' \
  --dry-run=client -o yaml |
  kubectl --context "${context_name}" -n "${namespace}" apply -f -

sed "s|TERZO_IMAGE|${TERZO_IMAGE}|" tryout/examples/terzo.yaml |
  kubectl --context "${context_name}" -n "${namespace}" apply -f -
kubectl --context "${context_name}" -n "${namespace}" wait --for=condition=Available=true terzo/tryout --timeout=300s
kubectl --context "${context_name}" -n "${namespace}" get terzo/tryout -o wide

query_output="$(kubectl --context "${context_name}" -n "${namespace}" exec statefulset/tryout -- \
  terzo --db-dir /var/lib/terzo -q --list \
  -c 'create database tryoutdb' \
  -c 'let answer = 40 + 2' \
  -c 'query answer' \
  -c 'close database')"
echo "${query_output}"
echo "${query_output}" | grep -q "(int 42)"

echo "PASS: Kubernetes provisioning and Terzo query verification succeeded"
