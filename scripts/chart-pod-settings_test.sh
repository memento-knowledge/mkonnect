#!/usr/bin/env bash

# Verifies three settings of the connector Deployment:
#
# - fsGroupChangePolicy is OnRootMismatch, so that Kubernetes does not add group access to the
#   0600 signing key each time the data volume is mounted (the connector refuses such a key);
# - nodeSelector is rendered from the values, and is absent when it is empty or missing (a
#   release upgraded with Helm 3's `--reuse-values` has no such key);
# - strategy is rendered from the values, and is absent in the same two cases, so that existing
#   releases keep the Kubernetes default.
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

# section <indent> <key> <helm args...> prints the lines nested under `key:` at that indentation of
# the connector Deployment.
section() {
  local indent=$1 key=$2
  shift 2
  helm template t "$chart" "${common[@]}" "$@" --show-only templates/deployment.yaml |
    awk -v start="$indent$key:" -v nested="$indent  " '
      $0 == start { inside = 1; next }
      inside && index($0, nested) != 1 { exit }
      inside { print }'
}

# pod_section and deployment_section read a key of the pod spec and of the Deployment spec.
pod_section() { section '      ' "$@"; }
deployment_section() { section '  ' "$@"; }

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

# 4. No update strategy by default, nor when the key is missing from the values.
for args in '' '--set strategy=null'; do
  # shellcheck disable=SC2086 # split into separate arguments on purpose
  out=$(helm template t "$chart" "${common[@]}" $args)
  if grep -qE '^ *(strategy|rollingUpdate):' <<<"$out"; then
    fail "strategy rendered with no strategy set (${args:-defaults})"
  fi
done

# 5. The strategy is rendered at the Deployment level, as given.
got=$(deployment_section strategy --set strategy.type=Recreate)
[ "$got" = '    type: Recreate' ] || fail "unexpected Recreate strategy:
$got"
want='    rollingUpdate:
      maxSurge: 0
      maxUnavailable: 1
    type: RollingUpdate'
got=$(deployment_section strategy --set strategy.type=RollingUpdate \
  --set strategy.rollingUpdate.maxSurge=0 --set strategy.rollingUpdate.maxUnavailable=1)
[ "$got" = "$want" ] || fail "unexpected RollingUpdate strategy:
$got"

# 6. A bare string is refused with a message that names the value, instead of failing at the API
#    server.
if err=$(helm template t "$chart" "${common[@]}" --set strategy=Recreate 2>&1 >/dev/null); then
  fail "a strategy that is not a map was accepted"
fi
grep -q 'strategy must be a map' <<<"$err" || fail "unexpected error for strategy=Recreate: $err"

printf 'chart pod settings tests passed\n'
