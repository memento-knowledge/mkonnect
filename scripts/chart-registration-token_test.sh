#!/usr/bin/env bash

# Verifies how the Helm chart delivers the connector's one-time registration token: from the
# chart's own Secret as REGISTRATION_TOKEN (config.registrationToken), or from an existing Secret
# mounted as a file and named by REGISTRATION_TOKEN_FILE (config.registrationTokenSecret).

set -euo pipefail

root=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)
chart="$root/charts/mkonnect"

common=(--set image.repository=example/repo
  --set config.gatewayUrl=wss://example.invalid/ws
  --set config.connectorId=00000000-0000-0000-0000-000000000000)

fail() {
  printf 'chart registration-token test failed: %s\n' "$1" >&2
  exit 1
}

render() {
  helm template t "$chart" "${common[@]}" "$@"
}

expect_failure() {
  local message=$1
  shift
  local out
  if out=$(render "$@" 2>&1); then
    fail "chart rendered instead of failing with: $message"
  fi
  grep -qF "$message" <<<"$out" || fail "expected failure '$message', got: $out"
}

# base64 of the literal token used below, as the chart writes it into its Secret.
value_token=example-token-value
value_token_b64=$(printf %s "$value_token" | base64)

# 1. Nothing set: the chart's Secret carries an empty REGISTRATION_TOKEN, as before, and no
#    token file is mounted.
out=$(render)
grep -q 'REGISTRATION_TOKEN: ""' <<<"$out" || fail "empty REGISTRATION_TOKEN not rendered by default"
if grep -qE 'REGISTRATION_TOKEN_FILE|registration-token' <<<"$out"; then
  fail "token file artifacts rendered without config.registrationTokenSecret.name"
fi

# 2. The value path: the token is written into the chart's Secret.
out=$(render --set "config.registrationToken=$value_token")
grep -q "REGISTRATION_TOKEN: \"$value_token_b64\"" <<<"$out" || fail "config.registrationToken not written into the chart's Secret"
if grep -q 'REGISTRATION_TOKEN_FILE' <<<"$out"; then
  fail "REGISTRATION_TOKEN_FILE set on the value path"
fi

# 3. The existing-Secret path: the token is mounted read-only as a file, the chart's Secret has
#    no REGISTRATION_TOKEN, and config.registrationToken is ignored.
out=$(render --set config.registrationTokenSecret.name=my-token --set "config.registrationToken=$value_token")
if grep -q 'REGISTRATION_TOKEN:' <<<"$out"; then
  fail "REGISTRATION_TOKEN written into the chart's Secret although an existing Secret is referenced"
fi
if grep -qF "$value_token_b64" <<<"$out"; then
  fail "config.registrationToken rendered although config.registrationTokenSecret.name is set"
fi
grep -q 'name: REGISTRATION_TOKEN_FILE' <<<"$out" || fail "REGISTRATION_TOKEN_FILE env not rendered"
grep -q 'value: "/etc/mkonnect-registration-token/registration-token"' <<<"$out" ||
  fail "REGISTRATION_TOKEN_FILE value wrong"
grep -q 'mountPath: "/etc/mkonnect-registration-token"' <<<"$out" || fail "token mountPath not rendered"
grep -q 'secretName: "my-token"' <<<"$out" || fail "token Secret volume not rendered"
token_volume=$(sed -n '/- name: registration-token$/,$p' <<<"$out" | sed -n '/secret:/,/path:/p')
grep -q 'defaultMode: 0440' <<<"$token_volume" || fail "token volume defaultMode not 0440"
grep -q 'key: "registration-token"' <<<"$token_volume" || fail "token volume key wrong"

# 4. A custom key names both the projected file and REGISTRATION_TOKEN_FILE.
out=$(render --set config.registrationTokenSecret.name=my-token --set config.registrationTokenSecret.key=token)
grep -q 'value: "/etc/mkonnect-registration-token/token"' <<<"$out" || fail "custom key not used in REGISTRATION_TOKEN_FILE"
grep -q 'key: "token"' <<<"$out" || fail "custom key not used in the token volume"

# 5. The token mount coexists with the credentials and CA-bundle mounts.
out=$(render --set config.registrationTokenSecret.name=my-token \
  --set credentials.secretName=my-creds --set caBundle.secretName=my-ca)
for volume in registration-token credentials ca-bundle; do
  grep -q "name: $volume\$" <<<"$out" || fail "volume $volume missing when all three Secrets are set"
done

# 6. Invalid settings fail the render with a clear message.
expect_failure "config.registrationTokenSecret.key is required" \
  --set config.registrationTokenSecret.name=my-token --set config.registrationTokenSecret.key=
expect_failure "caBundle.mountPath must not be" \
  --set caBundle.secretName=my-ca --set caBundle.mountPath=/etc/mkonnect-registration-token
expect_failure "caBundle.mountPath must not be" \
  --set caBundle.secretName=my-ca --set caBundle.mountPath=/etc/mkonnect-registration-token/ca
# A directory that contains a reserved mount overlaps it too, whatever else is enabled.
for ancestor in / /etc /etc/ /etc/../etc; do
  expect_failure "caBundle.mountPath must not be" \
    --set caBundle.secretName=my-ca --set caBundle.mountPath="$ancestor"
  expect_failure "caBundle.mountPath must not be" \
    --set caBundle.secretName=my-ca --set caBundle.mountPath="$ancestor" \
    --set config.registrationTokenSecret.name=my-token
done
# A sibling whose name only starts like a reserved path does not overlap it.
for sibling in /etc/mkonnect-ca /etc/mkonnect-registration-token-ca /datastore; do
  render --set caBundle.secretName=my-ca --set caBundle.mountPath="$sibling" \
    --set config.registrationTokenSecret.name=my-token >/dev/null ||
    fail "a CA mountPath of $sibling was rejected although it overlaps no other mount"
done

expect_failure "config.registrationTokenSecret must be a map" \
  --set config.registrationTokenSecret=my-token

# A numeric-looking name or key in a values file (read as a float) keeps its digits.
values_file=$(mktemp)
trap 'rm -f "$values_file"' EXIT
printf 'config:\n  registrationTokenSecret:\n    name: 12345678\n    key: 20261214\n' >"$values_file"
out=$(render -f "$values_file")
grep -q 'secretName: "12345678"' <<<"$out" || fail "numeric Secret name not rendered as written"
grep -q 'value: "/etc/mkonnect-registration-token/20261214"' <<<"$out" || fail "numeric key not rendered as written"

# 7. Stored values from a chart without the setting (helm upgrade --reuse-values on Helm 3) render
#    as the value path did.
if ! diff <(render --set "config.registrationToken=$value_token") \
  <(render --set "config.registrationToken=$value_token" --set config.registrationTokenSecret=null) >/dev/null; then
  fail "render differs when the stored values have no config.registrationTokenSecret"
fi

# 8. No object carries a namespace: everything lands in the release's namespace.
out=$(helm template t "$chart" "${common[@]}" --namespace example-ns \
  --set config.registrationTokenSecret.name=my-token)
if grep -qE '^\s*namespace:' <<<"$out"; then
  fail "an object sets its own namespace instead of using the release's"
fi

printf 'chart registration-token tests passed\n'
