#!/usr/bin/env bash
# Healthy patches must not be rolled back, and a leftover back-out must not cancel later patches. Needs a builder
# mode deploy with hack/deploy.sh's demo timings. Prints one PASS or FAIL line per case and exits 1 if any failed.
#   t-pair      two patched images in one pod (automatic): both rollouts succeed on the same Deployment, and
#               backing one out leaves the other patched
#   t-names     an unpatched container whose name ends a patched one's name ("app" next to "my-app")
#   t-soak      scaled up during the soak onto a pod that takes a while to become ready, then to zero
#   t-unready   pods stop being ready during the soak and stay that way: still rolled back
#   t-digest    a back-out where the workload names the source by digest
#   t-pss       a namespace that enforces the restricted Pod Security level
#   t-optout    the namespace opts out during the soak: paused, then finishes after opting in again
#   t-leftover  copa.sh/fail-rollout=true set before the rollout: held, then resumes once it's removed
set -euo pipefail
K="kubectl --context ${KCTX:-kind-copa}"
NGINX=kind-registry:5000/library/nginx:1.25.3-alpine
REDIS=kind-registry:5000/library/redis:7.2.3-alpine
FAILED=0
TMP=$(mktemp -d)
trap 'rm -rf "$TMP"' EXIT
DONE='Succeeded|RolledBack|RecoveryFailed'

for i in nginx:1.25.3-alpine redis:7.2.3-alpine; do
  crane digest --insecure "localhost:5001/library/$i" >/dev/null 2>&1 || crane copy "$i" "localhost:5001/library/$i"
done
NGINX_DIGEST=$(crane digest --insecure localhost:5001/library/nginx:1.25.3-alpine)

result() { # NAME EXPECTED ACTUAL
  if [ "$2" = "$3" ]; then echo "PASS $1: $3"; else echo "FAIL $1: want '$2', got '$3'"; FAILED=1; fi
}
wait_for() { # SECONDS COMMAND
  local end=$((SECONDS + $1))
  until eval "$2"; do [ $SECONDS -lt $end ] || return 1; sleep 2; done
}
phases() { $K -n "$1" get patchrollouts -o jsonpath='{range .items[*]}{.status.phase}{"\n"}{end}' | sort | paste -sd' '; }
finished() { # NS COUNT: COUNT rollouts exist and all are in a final phase
  [ "$($K -n "$1" get patchrollouts -o jsonpath='{range .items[*]}{.status.phase}{"\n"}{end}' | grep -cE "^($DONE)$")" -ge "$2" ]
}
describe() {
  $K -n "$1" get patchrollouts -o jsonpath='{range .items[*]}{.status.phase}{": "}{.status.message}{"\n"}{range .status.workloads[*]}{"  "}{.name}{"="}{.phase}{" ("}{.message}{")\n"}{end}{end}' |
    sed 's|@sha256:\(.\{12\}\)[0-9a-f]*|@\1|g; s|^|     |'
}
ns() { # NAME
  $K delete namespace "$1" --ignore-not-found --wait >/dev/null
  $K create namespace "$1" >/dev/null
  $K label namespace "$1" copa.sh/patching=enabled copa.sh/approval=automatic >/dev/null
}
NGINX_PROBE='{httpGet: {path: /, port: 80}, periodSeconds: 3}'
deploy() { # NS REPLICAS CONTAINERS [DEPLOYMENT-ANNOTATIONS]
  local annotations=${4:-}
  $K apply -f - >/dev/null <<YAML
apiVersion: apps/v1
kind: Deployment
metadata: {name: web, namespace: $1, annotations: {$annotations}}
spec:
  replicas: $2
  selector: {matchLabels: {app: web}}
  strategy: {type: RollingUpdate, rollingUpdate: {maxUnavailable: 0, maxSurge: 1}}
  template:
    metadata: {labels: {app: web, copa.sh/rollout: enabled}}
    spec:
      terminationGracePeriodSeconds: 2
      containers:
$3
YAML
}

for n in t-pair t-names t-soak t-unready t-digest t-pss t-optout t-leftover; do ns $n; done
$K label namespace t-pss pod-security.kubernetes.io/enforce=restricted >/dev/null
deploy t-pair 2 "      - {name: web, image: '$NGINX', readinessProbe: $NGINX_PROBE}
      - {name: cache, image: '$REDIS', readinessProbe: {tcpSocket: {port: 6379}, periodSeconds: 3}}"
deploy t-names 2 "      - {name: my-app, image: '$NGINX', readinessProbe: $NGINX_PROBE}
      - {name: app, image: 'registry.k8s.io/pause:3.10'}"
# Ready after 25 seconds, so a scale-up is short of its replicas for a while.
deploy t-soak 2 "      - {name: web, image: '$NGINX', readinessProbe: {httpGet: {path: /, port: 80}, initialDelaySeconds: 25, periodSeconds: 3}}"
deploy t-unready 2 "      - {name: web, image: '$NGINX', readinessProbe: {httpGet: {path: /index.html, port: 80}, periodSeconds: 3, failureThreshold: 1}}"
deploy t-digest 2 "      - {name: web, image: 'kind-registry:5000/library/nginx@$NGINX_DIGEST', readinessProbe: $NGINX_PROBE}"
deploy t-pss 1 "      - name: cache
        image: '$REDIS'
        args: [--save, '', --dir, /tmp]
        readinessProbe: {tcpSocket: {port: 6379}, periodSeconds: 3}
        securityContext: {runAsUser: 999, runAsNonRoot: true, allowPrivilegeEscalation: false, capabilities: {drop: [ALL]}, seccompProfile: {type: RuntimeDefault}}"
deploy t-optout 2 "      - {name: web, image: '$NGINX', readinessProbe: $NGINX_PROBE}"
deploy t-leftover 2 "      - {name: web, image: '$NGINX', readinessProbe: $NGINX_PROBE}" "copa.sh/fail-rollout: 'true'"

# The leftover back-out holds the rollout; removing it lets the same rollout go ahead.
wait_for 600 "[ -n \"\$(phases t-leftover)\" ]" || true
sleep 15
result "leftover back-out holds a new rollout" AwaitingApproval "$(phases t-leftover)"
describe t-leftover
$K -n t-leftover annotate deploy web copa.sh/fail-rollout- >/dev/null

# These act as soon as their own rollout soaks, so they don't wait for each other.
scale_during_soak() {
  wait_for 900 "phases t-soak | grep -qE 'Soaking|$DONE'" || true
  $K -n t-soak scale deploy web --replicas=4 >/dev/null
  wait_for 60 "[ \"\$($K -n t-soak get deploy web -o jsonpath='{.status.availableReplicas}')\" = 4 ]" || true
  sleep 12
  phases t-soak >"$TMP/scaled"
  $K -n t-soak scale deploy web --replicas=0 >/dev/null
}
break_readiness_during_soak() {
  wait_for 900 "phases t-unready | grep -qE 'Soaking|$DONE'" || true
  phases t-unready >"$TMP/broken"
  for p in $($K -n t-unready get pods -l app=web -o name); do
    $K -n t-unready exec "$p" -- rm /usr/share/nginx/html/index.html || true # nothing restarts
  done
}
opt_out_during_soak() {
  wait_for 900 "phases t-optout | grep -qE 'Soaking|$DONE'" || true
  $K label namespace t-optout copa.sh/patching- >/dev/null
  sleep 25
  $K -n t-optout get patchrollouts -o jsonpath='{.items[0].status.phase} {.items[0].status.message}' >"$TMP/optout"
  $K label namespace t-optout copa.sh/patching=enabled >/dev/null
}
scale_during_soak & scale=$!
break_readiness_during_soak & unready=$!
opt_out_during_soak & optout=$!
wait $scale $unready $optout
result "namespace opted out during soak" "Selecting paused" "$(cut -d: -f1 "$TMP/optout")"
result "scale-up during soak" Soaking "$(cat "$TMP/scaled")"
result "t-unready was soaking when readiness broke" Soaking "$(cat "$TMP/broken")"

for n in t-names t-soak t-leftover t-digest t-pss t-optout; do wait_for 900 "finished $n 1" || true; done
wait_for 900 "finished t-pair 2" || true
wait_for 900 "finished t-unready 1" || true
result "two patched images in one pod" "Succeeded Succeeded" "$(phases t-pair)"; describe t-pair
result "container name that ends another's" Succeeded "$(phases t-names)"; describe t-names
result "scaled up, then to zero, during soak" Succeeded "$(phases t-soak)"; describe t-soak
result "readiness lost for good during soak" RolledBack "$(phases t-unready)"; describe t-unready
result "restricted Pod Security" Succeeded "$(phases t-pss)"; describe t-pss
result "namespace opted in again" Succeeded "$(phases t-optout)"; describe t-optout
result "leftover back-out removed" Succeeded "$(phases t-leftover)"; describe t-leftover

$K -n t-digest annotate deploy web copa.sh/fail-rollout=true >/dev/null
wait_for 400 "phases t-digest | grep -qE 'RolledBack|RecoveryFailed'" || true
result "back-out of a digest reference" RolledBack "$(phases t-digest)"; describe t-digest

# Backing out one image of a pod leaves the other one patched.
RO=$($K -n t-pair get patchrollouts -o jsonpath='{range .items[*]}{.metadata.name}{"\n"}{end}' | grep ^nginx)
$K -n t-pair annotate deploy web "copa.sh/fail-rollout=$RO" >/dev/null
wait_for 400 "phases t-pair | grep -qE 'RolledBack|RecoveryFailed'" || true
result "back-out of one of two images" "RolledBack Succeeded" "$(phases t-pair)"; describe t-pair
result "the other image keeps its patch" "cache patched, web source" "$($K -n t-pair get pods --field-selector=status.phase=Running -o json |
  python3 -c 'import json, sys
pods = [p for p in json.load(sys.stdin)["items"] if not p["metadata"].get("deletionTimestamp")]
print(", ".join(sorted({c["name"] + (" patched" if "/patched/" in c["image"] else " source") for p in pods for c in p["spec"]["containers"]})))')"
echo "--- images in t-pair"
$K -n t-pair get pods -o jsonpath='{range .items[*].spec.containers[*]}{.name}{" "}{.image}{"\n"}{end}' |
  sed 's|@sha256:\(.\{12\}\)[0-9a-f]*|@\1|' | sort | uniq -c
exit $FAILED
