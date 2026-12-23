#!/usr/bin/env bash
# Checks the whole path on a fresh `make kind deploy demo`: patch, approve, swap, restart, and back out.
set -euo pipefail
cd "$(dirname "$0")/.."
KCTX=${KCTX:-kind-copa}
K="kubectl --context ${KCTX}"
SOURCE=kind-registry:5000/library/nginx
PATCHED=registry.copa-registry.svc.cluster.local:5000/patched/
SOURCE_DIGEST=$(crane digest --insecure localhost:5001/library/nginx:1.25.3-alpine)

fail() { echo "FAIL: $*" >&2; exit 1; }

phase() { $K -n "$1" get patchrollouts -o jsonpath='{.items[0].status.phase}' 2>/dev/null || true; }

# wait_phase NS PHASE SECONDS: stops early if the rollout ends some other way.
wait_phase() {
  local ns=$1 want=$2 deadline=$((SECONDS + $3)) got="" last=""
  while [ "$SECONDS" -lt "$deadline" ]; do
    got=$(phase "$ns")
    if [ "$got" != "$last" ]; then echo "$(date -u +%T) ${ns}: ${got:-no rollout}"; last=$got; fi
    [ "$got" != "$want" ] || return 0
    case $got in RolledBack|RecoveryFailed|Superseded) fail "$ns rollout is $got, want $want" ;; esac
    sleep 5
  done
  fail "$ns rollout is ${got:-missing} after ${3}s, want $want"
}

# expect_images NS APP PREFIX: every current pod of the Deployment is ready and its image starts with PREFIX.
expect_images() {
  $K -n "$1" rollout status "deploy/$2" --timeout=2m
  $K -n "$1" get pods -l "app=$2" -o json | jq -e --arg prefix "$3" '
    [.items[] | select(.metadata.deletionTimestamp == null) | .spec.containers[0].image]
    | (length > 0 and all(startswith($prefix))) or error("images: \(.), want \($prefix)")' >/dev/null \
    || fail "$1/$2 runs the wrong image"
  echo "ok: $1/$2 runs $3"
}

echo "--- automatic approval"
wait_phase demo-dev Succeeded 1200
expect_images demo-dev web "$PATCHED"
expect_images demo-dev web-floating "${SOURCE}:1.25-alpine"
[ "$($K -n demo-dev get deploy web -o jsonpath='{.spec.template.spec.containers[0].image}')" = "${SOURCE}:1.25.3-alpine" ] \
  || fail "the Deployment's own image changed"

echo "--- manual approval"
wait_phase demo-prod AwaitingApproval 120
expect_images demo-prod web "${SOURCE}:1.25.3-alpine"
$K config use-context "$KCTX" >/dev/null   # the plugin uses the current context
PATH=$PWD/hack:$PATH kubectl copa approve -n demo-prod --all
wait_phase demo-prod Succeeded 600
expect_images demo-prod web "$PATCHED"

echo "--- back-out"
$K -n demo-dev annotate deploy web copa.sh/fail-rollout=true
wait_phase demo-dev RolledBack 600
expect_images demo-dev web "${SOURCE}@${SOURCE_DIGEST}"
expect_images demo-prod web "$PATCHED"

echo "PASS"
