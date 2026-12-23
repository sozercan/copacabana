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
  if [ $got = "$1" ]; then echo "  PASS $got: $4 -> $3"; else echo "  FAIL want $1, got $got: $4 -> $3 $(cat "${TMPDIR:-/tmp}/guard.$$")"; fi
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
entry denied "$HUB@$D" "$HUB@$D" "redis:1.25.3@$D"
