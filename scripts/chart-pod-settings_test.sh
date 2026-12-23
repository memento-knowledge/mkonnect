#!/usr/bin/env bash

# Verifies two pod-level settings of the connector Deployment:
#
# - fsGroupChangePolicy is OnRootMismatch, so that Kubernetes does not add group access to the
#   0600 signing key each time the data volume is mounted (the connector refuses such a key);
# - nodeSelector is rendered from the values, and is absent when it is empty or missing (a
#   release upgraded with Helm 3's `--reuse-values` has no such key).
#
# git-sync is not enabled here, so the output holds one Deployment: the connector's. It uses only
# `helm template`, which needs no cluster.

set -euo pipefail

root=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)
chart="$root/charts/mkonnect"

common=(--set image.repository=example/repo
  --set config.gatewayUrl=wss://example.invalid/ws
  --set config.connectorId=00000000-0000-0000-0000-000000000000)

fail() {
  printf 'chart pod settings test failed: %s\n' "$1" >&2
  exit 1
}

# pod_section <key> <helm args...> prints the lines nested under `key:` at the pod spec level.
pod_section() {
  local key=$1
  shift
  helm template t "$chart" "${common[@]}" "$@" --show-only templates/deployment.yaml |
    awk -v start="      $key:" '
      $0 == start { inside = 1; next }
      inside && !/^        / { exit }
      inside { print }'
}

# 1. The pod security context keeps its settings and applies fsGroup only when the volume root's
#    ownership or permissions do not match.
want='        runAsNonRoot: true
        runAsUser: 65532
        fsGroup: 65532
        fsGroupChangePolicy: OnRootMismatch'
got=$(pod_section securityContext | grep -v '^ *#')
[ "$got" = "$want" ] || fail "unexpected pod securityContext:
$got"

# 2. No node selector by default, nor when the key is missing from the values.
out=$(helm template t "$chart" "${common[@]}")
if grep -q 'nodeSelector' <<<"$out"; then
  fail "nodeSelector rendered by default"
fi
out=$(helm template t "$chart" "${common[@]}" --set nodeSelector=null)
if grep -q 'nodeSelector' <<<"$out"; then
  fail "nodeSelector rendered when the key is missing from the values"
fi

# 3. Labels are rendered at the pod level, and a value that looks like a boolean stays a string.
want='        example.com/pool: "true"
        kubernetes.io/arch: amd64'
got=$(pod_section nodeSelector \
  --set 'nodeSelector.kubernetes\.io/arch=amd64' \
  --set-string 'nodeSelector.example\.com/pool=true')
[ "$got" = "$want" ] || fail "unexpected nodeSelector:
$got"

printf 'chart pod settings tests passed\n'
