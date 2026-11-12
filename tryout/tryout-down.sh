#!/usr/bin/env bash
set -euo pipefail

cluster_name="terzo-operator-tryout"
if kind get clusters | grep -qx "${cluster_name}"; then
  kind delete cluster --name "${cluster_name}"
else
  echo "tryout cluster is already absent"
fi
