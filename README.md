<p align="center"><img src="docs/images/banner.svg" alt="copacabana: patches the container images your cluster is already running" width="100%"></p>

<p align="center">
  <a href="https://github.com/sozercan/copacabana/actions/workflows/ci.yml"><img src="https://github.com/sozercan/copacabana/actions/workflows/ci.yml/badge.svg" alt="CI status"></a>
</p>

Container images ship with a whole operating system's worth of packages, and those keep getting security fixes long
after the image was built. Copacabana finds the images your workloads run, applies the missing OS fixes with
[Copa](https://github.com/project-copacetic/copacetic), checks and signs the result, and gets it into your pods. Nobody
has to rebuild anything.

> [!NOTE]
> **This is a prototype.** It runs end to end on kind and isn't hardened. Read the [limits](docs/limits.md) before you
> build on it. Whether patches should reach pods through the image swap shown here or through pull requests is
> [still open](docs/pilot.md#open-question).

## How it works

<img src="docs/images/how-it-works.svg" alt="Build once per image: find, scan, patch, then verify and sign into your registry. Roll out per namespace: approve, swap, restart, watch. An unhealthy patch, or a team's undo, brings back the last good image." width="100%">

Your manifests don't change. The swap happens as each pod starts:

<img src="docs/images/image-swap.svg" alt="The Deployment and Git keep nginx:1.25.3. As a pod starts, Kubernetes admission looks the image up in the namespace's swap list and changes it to the patched one, pinned by digest." width="100%">

## Try it

You need Docker, kind, kubectl, crane and Go.

```sh
make kind deploy demo
kubectl get patchrollouts -A -w
```

Two namespaces start with an old nginx that has dozens of fixable vulnerabilities. `demo-dev` patches itself within a few
minutes. `demo-prod` waits for you:

```sh
PATH=$PWD/hack:$PATH kubectl copa approve -n demo-prod --all
```

Changed your mind? One annotation brings the old image back:

```sh
kubectl -n demo-dev annotate deploy web copa.sh/fail-rollout=true
```

More commands, modes and options: [Running it](docs/running.md).

## Opting in

Nothing is touched until a team asks for it, twice: once on the namespace, once on the workload.

```yaml
apiVersion: v1
kind: Namespace
metadata:
  name: shop
  labels:
    copa.sh/patching: enabled
    copa.sh/approval: automatic   # leave this out to approve each patch yourself
---
apiVersion: apps/v1
kind: Deployment
metadata: {name: web, namespace: shop}
spec:
  template:
    metadata:
      labels:
        copa.sh/rollout: enabled
```

## The five resources

<img src="docs/images/resources.svg" alt="SourceImage and PatchBuild are shared by the cluster and produce a signed patch. In each namespace a PatchRollout, approved by a PatchApproval, updates the SwapList that decides which image pods start with." width="100%">

## What keeps it safe

- **Patching is treated as untrusted.** It runs scripts from the image, so it gets its own node, no cluster credentials,
  and can only write to a staging area.
- **Only one job can sign.** It checks that the original layers are intact, the fixes are there and nothing new is
  vulnerable. The controller ignores anything without that signature.
- **Exact images, not tags.** Approvals, swaps and undo all name one digest. Moving a tag never changes what was approved.
- **Bad rollouts reverse themselves.** A crash, a wrong image or pods that stay unready bring back what ran before.

These have gaps, such as [what a signature doesn't prove](docs/limits.md).

## Read more

| Page | What's in it |
| --- | --- |
| [Design](docs/design.md) | The problem, the options and why it's built this way |
| [Pilot](docs/pilot.md) | How to try it on real workloads, and what 20 public images showed |
| [Running it](docs/running.md) | Commands, modes and deploy options |
| [Implementation](docs/implementation.md) | APIs, rollout phases, admission and jobs |
| [Validation](docs/validation.md) | What was tested, how, and the bugs it found |
| [Limits](docs/limits.md) | What it doesn't do yet |

<details>
<summary>Repository layout</summary>

```
api/v1alpha1/          CRD types
cmd/controller/        copa-rollout-controller
cmd/worker/            copa-worker: scan | build | verify | keygen
internal/controller/   one Controller: inventory, sourceimage + catalog, patchbuild + jobs, rollout + swaps + workloads,
                       missedswap. pass.go is what they share: read, decide, write, and stop at the first error
internal/worker/       scan, build and verify steps; each takes a typed JSON task
internal/attest/       in-toto statement, DSSE ed25519 sign/verify
internal/registry/     go-containerregistry helpers: resolve, tags, artifacts with subjects, referrers
internal/imageref/     normalization, aliases, floating-tag detection
config/                CRDs, RBAC, admission policies, builder namespace, in-cluster registry, controller
hack/                  kind-up.sh, deploy.sh, demo.sh, e2e.sh, uninstall.sh, kubectl-copa plugin; edge/ scenarios;
                       forge/ forged patches
```

</details>

[MIT](LICENSE)
