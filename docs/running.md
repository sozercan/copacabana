# Running it

Everything here is for a local kind cluster. `hack/deploy.sh` isn't meant for a real one.

You need Docker, kind, kubectl, crane and Go. The worker image uses the Copa release pinned in the `Makefile`
(`COPA_VERSION`). To try an unreleased Copa, set `COPA_SRC` to a checkout and it's built from there instead.

```sh
make kind      # kind cluster (Kubernetes 1.37) and a local registry: kind-registry:5000, or localhost:5001 from the host
make deploy    # build and push images, generate keys, install everything
make demo      # demo-dev (automatic approval) and demo-prod (needs a person), both running nginx:1.25.3-alpine
make test      # unit tests
make e2e       # after make demo: checks patching, approval and back-out; CI runs this on every PR
```

Demo timings are short (`--healthy-for=30s --soak=2m`); see `config/manager/controller.yaml`.

## Commands

| To | Run |
| --- | --- |
| See images and what they need | `kubectl get sourceimages` |
| See builds | `kubectl get patchbuilds -n copa-builder` |
| See rollouts | `kubectl get patchrollouts -A` |
| Approve | `PATH=$PWD/hack:$PATH kubectl copa approve -n demo-prod --all` |
| Undo a patch | `kubectl -n demo-dev annotate deploy web copa.sh/fail-rollout=true` |
| Accept later patches again | `kubectl -n demo-dev annotate deploy web copa.sh/fail-rollout-` |
| Rescan now | `kubectl annotate sourceimage <name> copa.sh/rebuild=now` |
| Build again even without new fixes | `kubectl annotate sourceimage <name> copa.sh/rebuild=force` |
| Remove copa, and move workloads back to their own images | `KCTX=kind-copa RESTART=true hack/uninstall.sh` |

## Modes

| `MODE` | Does |
| --- | --- |
| `report-only` | Lists images in use and scans them |
| `builder` | Everything |
| `consumer` | Rolls out patches another cluster built. No jobs, no signing key |

## Deploy options

Environment variables for `make deploy`:

| Variable | Default | Effect |
| --- | --- | --- |
| `REGISTRY` | `in-cluster` | `in-cluster`: staging and patched images in a Zot registry inside the cluster, over TLS, with separate push accounts for builders and the verifier. `external`: the host's `kind-registry` (no auth, plain HTTP) |
| `REGISTRY_REMOTE` | | `ip:port` of another cluster's registry NodePort, for consumer clusters |
| `MODE` | `builder` | `builder`, `consumer` or `report-only` |
| `PLATFORMS` | `linux/amd64` | Platforms to patch. A patch must cover every one of them that its source has |
| `ALLOW_EMULATION` | `false` | Build platforms without matching nodes under qemu |
| `REPLICAS` | `2` | Controller replicas (leader election) |
| `SOURCE_AUTH` | | Docker config with registry logins, for example to avoid Docker Hub's anonymous rate limit. Private sources are still skipped |
| `EXTRA_INSECURE` | | More plain-HTTP source registries |
| `NOTATION` | `false` | Also sign patched images with Notation (test certificate) for an image integrity policy; see `hack/edge/gatekeeper-policy.sh` |
| `IMAGE_REGISTRY`, `IN_CLUSTER_REGISTRY`, `TAG` | `localhost:5001`, `kind-registry:5000`, `dev` | Where the controller and worker images are pushed, the same registry as nodes reach it, and their tag |

## Releases

Pushing a `v*` tag runs CI, pushes both images (linux/amd64) to `ghcr.io/sozercan/copacabana/copa/` and creates a GitHub
release. A tag with a `-`, such as `v0.1.0-rc.1`, becomes a prerelease. To install released images instead of building:

```sh
SKIP_IMAGES=1 TAG=v0.1.0 IMAGE_REGISTRY=ghcr.io/sozercan/copacabana IN_CLUSTER_REGISTRY=ghcr.io/sozercan/copacabana make deploy
```
