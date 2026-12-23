#!/usr/bin/env bash
ROOT=$(cd "$(dirname "$0")/../.." && pwd)
SA=system:serviceaccount:copa-system:copa-rollout-controller
Z=0000000000000000000000000000000000000000000000000000000000000000
kubectl -n demo-dev patch swaplist copa --type=json -p '[{"op":"remove","path":"/spec/images/x"}]' --as=$SA | tail -1
echo "- stray key with valid-looking target:"
kubectl -n demo-dev patch swaplist copa --type=merge -p "{\"spec\":{\"images\":{\"x\":\"kind-registry:5000/patched/a/b@sha256:$Z\"}}}" --as=$SA 2>&1 | grep -o "denied request.*\|patched$"
echo "- alias pointed at a different patched digest:"
kubectl -n demo-dev patch swaplist copa --type=merge -p "{\"spec\":{\"images\":{\"kind-registry:5000/library/nginx:1.25.3-alpine\":\"kind-registry:5000/patched/kind-registry-5000/library/nginx@sha256:$Z\"}}}" --as=$SA 2>&1 | grep -o "denied request.*\|patched$"
echo "- entry selected ref with path traversal (images updated consistently):"
kubectl -n demo-dev get swaplist copa -o json | python3 -c "
import json,sys; s=json.load(sys.stdin); bad='kind-registry:5000/patched/../evil@sha256:$Z'
s['spec']['entries'][0]['selected']['ref']=bad
for k in list(s['spec']['images']): s['spec']['images'][k]=bad
print(json.dumps(s))" | kubectl replace -f - --as=$SA 2>&1 | grep -o "denied request.*\|replaced$"
echo "- fallback not pinned to the source digest:"
kubectl -n demo-dev get swaplist copa -o json | python3 -c "
import json,sys; s=json.load(sys.stdin); s['spec']['entries'][0]['fallback']='kind-registry:5000/library/nginx:1.25.3-alpine'
print(json.dumps(s))" | kubectl replace -f - --as=$SA 2>&1 | grep -o "denied request.*\|replaced$"
echo "- no-op rewrite of the current, valid object:"
kubectl -n demo-dev get swaplist copa -o json | kubectl replace -f - --as=$SA 2>&1 | tail -1
# These need only an opted-in namespace. Nothing is stored.
echo "- which image strings an entry may swap, and to what:"
kubectl create ns t-guard --dry-run=client -o yaml | kubectl apply -f - >/dev/null; kubectl label ns t-guard copa.sh/patching=enabled --overwrite >/dev/null
D=sha256:$Z; HUB=index.docker.io/library/nginx
entry() { # WANT SOURCE FALLBACK ALIAS
  local got=allowed
  kubectl create --dry-run=server --as=$SA -f - >/dev/null 2>"${TMPDIR:-/tmp}/guard.$$" <<YAML || got=denied
{apiVersion: rollout.copa.sh/v1alpha1, kind: SwapList, metadata: {name: copa, namespace: t-guard},
 spec: {images: {"$4": "$3"}, entries: [{source: "$2", sourceDigest: "$D", fallback: "$3", aliases: ["$4"]}]}}
YAML
  if [ $got = denied ] && ! grep -q "'copa-swaplist-guard'" "${TMPDIR:-/tmp}/guard.$$"; then got="another error"; fi
  if [ "$got" = "$1" ]; then echo "  PASS $got: $4 -> $3"; else echo "  FAIL want $1, got $got: $4 -> $3 $(cat "${TMPDIR:-/tmp}/guard.$$")"; fi
  rm -f "${TMPDIR:-/tmp}/guard.$$"
}
for a in nginx:1.25.3 library/nginx:1.25.3 docker.io/nginx:1.25.3 docker.io/library/nginx:1.25.3 index.docker.io/nginx:1.25.3 $HUB:1.25.3; do
  entry allowed $HUB:1.25.3 "$HUB@$D" "$a"
done
entry allowed "$HUB@$D" "$HUB@$D" "nginx:1.25.3@$D"
entry allowed "$HUB@$D" "$HUB@$D" "nginx@$D"
entry allowed kind-registry:5000/library/nginx:1 "kind-registry:5000/library/nginx@$D" kind-registry:5000/library/nginx:1
entry denied $HUB:1.25.3 "evil.example/nginx@$D" nginx:1.25.3
entry denied evil.example/nginx:1.25.3 "evil.example/nginx@$D" nginx:1.25.3
entry denied $HUB:1.25.3 "$HUB@$D" redis:7.2.3
entry denied index.docker.io/evil/nginx:1.25.3 "index.docker.io/evil/nginx@$D" nginx:1.25.3
entry denied "$HUB@${D%0}1" "$HUB@$D" "nginx@${D%0}1"
entry denied "$HUB@$D" "$HUB@$D" "redis:1.25.3@$D"
echo "- which Jobs the controller may create:"
WORKER=$(kubectl -n copa-system get deploy copa-rollout-controller -o jsonpath='{.spec.template.spec.containers[0].args}' | grep -o -- '--worker-image=[^"]*' | cut -d= -f2-)
job() { # WANT LABEL NAMESPACE SERVICEACCOUNT IMAGE EXTRA-CONTAINER-FIELDS EXTRA-POD-FIELDS
  # WANT is "allowed", or part of the policy's message: any other error, such as a bad manifest, isn't a denial.
  local out
  if out=$(kubectl create --dry-run=server --as=$SA -f - 2>&1 <<YAML
{apiVersion: batch/v1, kind: Job, metadata: {name: guard, namespace: $3}, spec: {template: {metadata: {labels: {${LABELS-copa.sh/stage: scan}}}, spec: {
  restartPolicy: Never, automountServiceAccountToken: false, serviceAccountName: $4,
  containers: [{name: worker, image: "$5", command: [/usr/local/bin/copa-worker]${6:+, $6}}]${7:+, $7}}}}}
YAML
  ); then out=allowed; fi
  case $out in
    allowed) [ "$1" = allowed ] && echo "  PASS allowed: $2" || echo "  FAIL allowed: $2" ;;
    *"'copa-controller-jobs'"*"$1"*) echo "  PASS denied: $2" ;;
    *) echo "  FAIL $2: want '$1', got: $out" ;;
  esac
}
job allowed "a plain scan" copa-builder copa-scan "$WORKER"
job allowed "verify with the signing key" copa-verifier copa-verify "$WORKER" "" "volumes: [{name: k, secret: {secretName: copa-signing-key}}]"
LABELS='' job "copa.sh/stage label" "no stage label, so no NetworkPolicy" copa-builder copa-scan "$WORKER"
job "privileged containers" "privileged" copa-builder copa-scan "$WORKER" "securityContext: {privileged: true}"
job "only mount" "host path" copa-builder copa-scan "$WORKER" "" "volumes: [{name: h, hostPath: {path: /}}]"
job "host's namespaces" "host PID" copa-builder copa-scan "$WORKER" "" "hostPID: true"
job "only run the worker" "another image" copa-builder copa-scan busybox:1.36.1
job "Job identity" "another service account" copa-builder default "$WORKER"
job "only mount" "the signing key outside the verifier" copa-builder copa-scan "$WORKER" "" "volumes: [{name: k, secret: {secretName: copa-signing-key}}]"
job "only mount" "a service account token" copa-builder copa-scan "$WORKER" "" "volumes: [{name: t, projected: {sources: [{serviceAccountToken: {path: t}}]}}]"
