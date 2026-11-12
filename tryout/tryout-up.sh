#!/usr/bin/env bash
set -euo pipefail

cluster_name="terzo-operator-tryout"
context_name="kind-${cluster_name}"
operator_image="terzo-operator:tryout"
node_image="kindest/node:v1.33.1@sha256:050072256b9a903bd914c0b2866828150cb229cea0efe5892e2b644d5dd3b34f"

for command in docker kind kubectl kustomize; do
  command -v "${command}" >/dev/null || {
    echo "missing required command: ${command}" >&2
    exit 1
  }
done

if ! kind get clusters | grep -qx "${cluster_name}"; then
  kind create cluster --name "${cluster_name}" --image "${node_image}" --config tryout/kind-cluster.yaml
fi

test "$(kubectl config current-context)" = "${context_name}" || {
  echo "refusing to deploy: current context is not ${context_name}" >&2
  exit 1
}

make docker-build IMG="${operator_image}"
kind load docker-image "${operator_image}" --name "${cluster_name}"
kustomize build config/default |
  sed "s#image: controller:latest#image: ${operator_image}#" |
  kubectl --context "${context_name}" apply -f -
kubectl --context "${context_name}" -n terzo-operator-system rollout status deployment/terzo-operator-controller-manager --timeout=180s

echo "tryout ready on context ${context_name}"
