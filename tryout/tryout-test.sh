#!/usr/bin/env bash
set -euo pipefail

context_name="kind-terzo-operator-tryout"
namespace="terzo-tryout"

if [[ -z "${TERZO_IMAGE:-}" ]]; then
  echo "SKIP: set TERZO_IMAGE to a digest-pinned image containing the terzo executable"
  exit 0
fi

test "$(kubectl config current-context)" = "${context_name}" || {
  echo "refusing to test: current context is not ${context_name}" >&2
  exit 1
}

kubectl --context "${context_name}" create namespace "${namespace}" --dry-run=client -o yaml |
  kubectl --context "${context_name}" apply -f -
sed "s|TERZO_IMAGE|${TERZO_IMAGE}|" tryout/examples/terzo.yaml |
  kubectl --context "${context_name}" -n "${namespace}" apply -f -
kubectl --context "${context_name}" -n "${namespace}" wait --for=condition=Available=true terzo/tryout --timeout=300s
kubectl --context "${context_name}" -n "${namespace}" get terzo/tryout -o wide

echo "PASS: Kubernetes provisioning smoke; no semantic Flight SQL query was executed"
