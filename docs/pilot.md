# Pilot

What to run before deciding how patches reach teams, and what a first run on kind showed.

## Open question

A finished patch can reach pods in two ways. Neither is chosen yet, and the pilot should help decide.

| | Swap at admission | Auto-merged PR |
| --- | --- | --- |
| How | Kubernetes changes the image as each pod starts, and the controller restarts Deployments | A bot changes the image in the team's deployment config, and the PR merges itself when checks pass |
| Git shows | The original image | The patched image |
| Rollout and rollback | The controller | The team's deploy tools |
| Speed | Minutes after approval | As long as checks, merge and deploy take |
| State | Built, prototype | Not built |

PRs would be the simpler system to run. Swaps are worth their extra machinery if PRs turn out too slow, or if teams
don't want PRs for this.

The PR way depends on where teams keep their deployment config and which bot they use, and these need an answer first:

- **The original image must stay recorded.** Once a PR puts `patched/...@sha256:...` in the config, the controller sees
  that as the source and loses the image it was built from. Git needs both: the version the team chose, and the patched
  digest that runs. Test two patches in a row, not one.
- **Merging isn't a rollout.** Kubernetes doesn't roll a failed Deployment back by itself, and not every GitOps setup
  does. Decide what puts the last good digest back in Git, and what stops the failed one from being proposed again.
- **The baseline is what you have.** A central Copa pipeline that's fed the list of running images, with an auto-merging
  update bot, may be enough without a controller in the cluster.

## Run it

Use a non-production cluster. Labelling a pod template restarts that workload's pods once. Nothing else here restarts
or changes them, as long as no namespace has `copa.sh/approval=automatic` and nobody creates a `PatchApproval`.

1. **Report only.** Deploy with `MODE=report-only`, then label namespaces `copa.sh/patching=enabled` and pod templates
   `copa.sh/rollout=enabled`.

   ```sh
   kubectl get sourceimages
   ```

   This shows which images have fixes waiting. It doesn't show whether Copa can apply them.
2. **Build, without rolling out.** Deploy with `MODE=builder`, and leave namespaces without `copa.sh/approval=automatic`.
   Patches are built, verified and signed, and every rollout stops at `AwaitingApproval`.

   ```sh
   kubectl get patchbuilds -n copa-builder
   kubectl get sourceimages -o custom-columns='IMAGE:.status.references[0],PATCH:.status.current.tag,GAP:.status.gap'
   ```

`hack/deploy.sh` is written for kind. Another cluster needs its own registry, identities and node pool; see
[design.md](design.md).

## Measure

| Question | How |
| --- | --- |
| How many images can be patched? | Sources with a verified patch, out of those with fixes. Group the rest by reason |
| How long is a fix available before it runs, today? | From the distro's fix to the pod's start, for a sample of recent PRs: time to open, to merge, to deploy |
| How much of that would auto-merge remove? | The time to merge, plus any wait for a scheduled scan |

This shows which images can be patched. It doesn't measure how fast or how safely PRs deliver patches: past merge times
only hint at that. Trying it on one application, with a second patch, a version upgrade and a rollback, does.

Report images as patched or not, rather than by number of findings. Counts are dominated by packages that don't run.

Admission swaps fit if the time left with auto-merged PRs is still longer than your patching deadline, and the
platform may choose an image that Git doesn't show.

## First run, December 2026

20 public images from late 2023 on kind, `linux/amd64`, Copa 0.16.0. They were picked by hand, so the share says little
about another cluster.

| Result | Images |
| --- | --- |
| Patched, no fixable OS findings left (13) | Argo CD, Grafana, httpd, MariaDB, memcached, nginx (Debian, Alpine), Node (Alpine), Python slim, RabbitMQ, Redis (Debian, Alpine), Traefik |
| No OS packages to patch (2) | BusyBox, Prometheus |
| Copa failed (3) | MySQL: Copa refuses Oracle Linux. HAProxy, CoreDNS: Debian 11's `busybox-static` update returns 404 |
| Skipped by mistake (2) | `postgres:16.1`, `ubi9/nginx-122:1-45`: taken for floating tags |

After that was fixed, a second run tried the last two:

| Image | Result |
| --- | --- |
| `postgres:16.1` | Patched, which makes 14 of 20 |
| `ubi9/nginx-122:1-45` | Verification refused the patch: the update pulled in `gawk-all-langpacks`, which has a finding (CVE-2023-4156) the source image doesn't. `--allow-new-vulnerabilities` accepts such patches, for every image |

Scanning took 5 minutes, and builds 26 to 126 seconds each, four at a time.

- **Counts mislead.** `redis:7.2.3` has 10,374 fixable findings, 10,073 of them in `linux-libc-dev`, kernel headers that
  aren't running code.
- **Two-part versions** such as `16.1` are now compared with the repository's other tags instead of always skipped.
- **A rate limit looked like a gap.** One scan hit the registry's quota, and would have waited a day for the next try.
  Failed builds are now retried after 10 minutes, then at doubling intervals up to the rescan interval.
