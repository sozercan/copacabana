# Validation

Everything here ran on kind (Kubernetes 1.37, three nodes) on a 16-core VM, with the real Copa, rootless BuildKit,
Trivy 0.76.1, Zot 2.1.23, Argo CD 3.6.0, and Gatekeeper 3.23.1 with Ratify 1.4.8 (Kyverno 1.19.2 before it). Scripts are in `hack/edge/`; the forged-patch tool
is `hack/forge/`. Earlier rounds (forged patches, rollback on readiness failure, mid-rollout changes, tag drift,
the missed-swap detector, SwapList abuse) are at the [end](#first-round).

Default deploy for these runs: `REGISTRY=in-cluster`, two controller replicas with leader election.

## In-cluster registry (option 2)

Staging and patched images live in a Zot registry inside the cluster (`config/registry/zot.yaml`), served over
TLS from a generated CA that node containerd, BuildKit, the controller and Jobs trust. Source images stay wherever
teams keep them.

| Check | Result |
| --- | --- |
| Build, verify, promote, roll out (`demo-dev` automatic, `demo-prod` approved) | Pass. Nodes pull the patched image from the in-cluster registry |
| Per-account access (Zot access control) | Anonymous: read `patched/*` only. Builder: write `staging/*`, denied on `patched/*`. Verifier: write `patched/*`, read `staging/*`, denied writing `staging/*`. Other paths 403 |
| Referrers | Attestations and Notation signatures use the registry's referrers API; no fallback tags |
| TLS | Plain HTTP refused; full scan, build, verify and sign pipeline re-run over TLS |
| Registry down mid-build | Build fails at `build`, last good patch stays current, gap recorded |
| Registry down during a rollout | `ErrImagePull`, deadline, rolled back to the pinned source |
| Consumer cluster using this registry | Pass (see below) |

The registry is a runtime dependency once patches roll out: a pod rescheduled to a node without the image needs
it. It runs one replica on a ReadWriteOnce volume here.

## Results by area

| Area | Result | Bugs fixed |
| --- | --- | --- |
| Docker Hub short names, long forms, `tag@digest` | Pass | `tag@digest` was never swapped (only standard spellings were aliases) and recovery then failed; the missed-swap detector didn't notice. Aliases now include the spellings Deployments use; the detector compares normalized references, which also catches pods whose template copied a stale `copa.sh/swapped` annotation |
| Private source registry (htpasswd) | Skipped by design, with a `PrivateSource` warning event | Added: credentials for the controller and Jobs, and an `ImageNotResolved` warning event when an image can't be read (was only a log line). Patching a private source made its layers readable anonymously from `patched/**`, so sources that can't be read without credentials are no longer patched |
| Argo CD, automated sync + self-heal + prune | Pass. App stayed `Synced/Healthy`, the restart annotation wasn't reverted; a forced `Replace=true` sync recreated pods, which admission patched again | |
| Isolation | NetworkPolicies enforced; Pod Security as intended; Job service accounts have no permissions or tokens | Kubelets on node IPs were reachable from Job pods (added node exclusions). The controller's cluster-wide RBAC is now limited by two ValidatingAdmissionPolicies: opted-in namespaces only, pods only as dry runs, Deployments only the `kubectl.kubernetes.io/restartedAt` pod-template annotation |
| Multi-revision lifecycle | Pass. Back-out of `-2` restored `-1` (the previous patch, not the source) | Added `copa.sh/rebuild=force` |
| Failure injection | Registry down, Trivy down, BuildKit killed, Job deadline: build fails at the right stage, last patch kept. Leader killed mid-build: standby finished it | A cordoned builder node looked like a slow scan for 30 minutes; the PatchBuild now says the pod can't be scheduled |
| StatefulSets, DaemonSets, CronJobs, bare pods, HPA scaling, PDBs | Pass | Scaling mid-restart was treated as a team deploy (generation changed), skipping health checks; now compares the pod template. StatefulSet, DaemonSet and CronJob images weren't inventoried; rollouts now list StatefulSets and DaemonSets as not restarted |
| Copa distros | Debian, Ubuntu, Alpine 3.14 (EOL): promoted. UBI8: verification blocked it (57 new vulnerabilities from packages the update pulled in). Debian buster (EOL), Azure Linux 3, an old distroless digest: Copa failed, gap recorded | |
| Multi-platform (amd64 + arm64 under qemu) | Pass. arm64 image runs with updated packages | `arm64/v8` never matched `linux/arm64`, so arm64 was dropped silently. SourceImage platforms were frozen at creation. A platform change left an incomplete patch current and never rebuilt |
| Scale | 30 rollouts in 9m11s; controller 41 MiB | SwapList guard hit the CEL cost limit at 100–250 entries per namespace (now linear; 500 entries fine, ~800 is the object-size ceiling). The restart limit of 2 was exceeded under parallel reconciles (now 2) |
| Notation + Gatekeeper/Ratify (`notation-gatekeeper.sh`; replaced the Kyverno check, same results) | Signed patch admitted, and a new namespace rolled out to it through the controller's dry run; unsigned patch denied whether swapped or referenced directly, and a scale-up onto it fails at the ReplicaSet; source images never reach Ratify | Needed TLS on the registry. Publishing is now atomic: tag written after the attestation and signature. `notation cert generate-test` certificates expire after a day and signing then failed, so deploy now makes a longer-lived one with openssl. Gatekeeper's webhook is limited to Pods: with `failurePolicy: Fail` on every resource it blocked Lease renewals and deadlocked the cluster. Ratify's tag-to-digest mutation is off, as Kyverno's was, so tags still reach the swap policy |
| False rollbacks (`false-rollbacks.sh`, Copa 0.16.0 and `main` at `1b9891ca1`) | Pass. Two patched images in one pod, backing out one of them, scaling during the soak, a leftover back-out, and backing out a digest reference | Every rollout checked all swapped containers, so a second patched image failed the rollout and then its recovery. A container whose name ended a patched one's failed the same way. A scale-up during the soak rolled the patch back, and scaling to zero failed. A leftover `copa.sh/fail-rollout=true` cancelled every later patch; it now holds them. Backing out a digest reference ended in `RecoveryFailed`. Verification rejected every patch from Copa versions that set `sh.copa.patch.*` labels |
| Crashes, moving tags, repeated back-outs (`false-rollbacks.sh`) | Pass. Every controller replica killed mid-restart and mid-recovery: resumed, each Deployment restarted once. Tag moved to other content and back: patched each time. One `fail-rollout=true` with two patches: only the newer one undone | A crash between restoring the mapping and saving the status lost the recovery. One Deployment that rejected its restart had the others restarted on every retry. Recovery after a tag moved went to the new content. One back-out request undid two patches. Workloads the team redeployed mid-rollout kept a failed patch |
| Leader election, uninstall | Pass on a second cluster | Added leader election and `hack/uninstall.sh` |
| Consumer cluster | Pass. Second kind cluster in consumer mode used this cluster's patches; no builds, Jobs or signing key there | |

## Findings that need decisions

- **Turning on signature enforcement** blocks scale-ups of workloads whose selected patch predates signing.
  Force-rebuild everything selected first.
- **Docker Hub's anonymous rate limit** hit scan Jobs after a handful of images. Use `SOURCE_AUTH` with Docker Hub
  credentials or a pull-through mirror.
- **API server reachability** from Job pods: still reachable under kindnet even with its node address excluded.
  Job pods carry no token. Check on the target CNI.
- **Old revisions** aren't garbage-collected. Any retention policy must keep revisions a SwapList selects or
  records as previous.
- **Failed builds** are retried after 10 minutes, then at doubling intervals up to the rescan interval.
- **StatefulSets and DaemonSets** aren't restarted by the controller; their pods are patched when recreated.
- **Copa failures** worth reporting upstream: Azure Linux 3 version check, distroless debian11 `busybox-static` 404.

## Not run

- 24-hour soak and daily rescans (time-based logic ran with short settings)
- Real arm64 nodes, and one platform failing while the other succeeds
- Flux, Notation with a real CA or Key Vault, CRD version conversion, envtest

## First round

- MutatingAdmissionPolicy swaps containers and init containers by name, annotates the pod, leaves
  unlabelled pods and non-matching containers alone, and allows pods when the namespace has no SwapList.
- The SwapList guard rejects writes from anyone but the controller and `copa:platform-admins`, and rejects
  targets outside `patched/*` that aren't digest-pinned or the recorded fallback.
- Scan, build (rootless BuildKit in a pod on the tainted builder node), verify and promotion of
  `nginx:1.25.3-alpine` (74 fixable OS CVEs) in about 25 seconds.
- Copa kept all 8 source layers and appended 2; the only config changes were the labels Copa sets (`BaseImage`, and `sh.copa.patch.*` in newer versions).
- Automatic approval in `demo-dev`, `PatchApproval` in `demo-prod`, bounded restarts, runtime `imageID` check,
  soak, `Succeeded`.
- Team back-out after success: the first patch rolled back to the pinned source digest, pods replaced and
  re-checked, `demo-prod` unaffected, and the rolled-back candidate not proposed again.
- A rescan of a current patch with no new fixes ends `NothingToFix` instead of building a new revision.
- A floating tag (`1.25-alpine`) on the same digest is listed but never swapped.

### Edge cases

Scripts in `hack/edge/` (start with `setup.sh`) and the forged-patch tool in `hack/forge/` reproduce these.

| Case | Result |
| --- | --- |
| Signing key rotated; old `-1` still in `patched/*` | Ignored ("no valid attestation from the trusted key"); `-2` built and rolled out |
| Forged revisions: replayed genuine attestation on a new index, attacker-signed index | Ignored; `UnverifiedPatch` warning event when they're newer than the trusted revision; no rollout |
| Genuine index re-tagged as a newer revision | Same digest, so no new rollout |
| Patch breaks readiness | Deadline exceeded, restored to the pinned source, `RolledBack` |
| PatchApproval for the wrong digest | Ignored, stays `AwaitingApproval` |
| Deployments created while awaiting approval, or after the rollout started | Tracked and restarted |
| Team deploys mid-restart / removes opt-in label / deletes the Deployment | `Superseded` / `OptedOut` (source image) / `Superseded`; rollout still succeeds |
| Controller killed mid-restart | Resumes and finishes |
| Recreate strategy, no readiness probe | `Ineligible`, not restarted; new pods still swapped at admission |
| Init container pinning the source by digest | Separate rollout for the digest reference; init container swapped |
| Back-out requested from a Deployment the rollout never tracked | Honored; that Deployment's admitted pods are restarted onto the restored image |
| Two patched images in one Deployment | Restarted by one rollout at a time; each rollout checks only its own containers |
| Scale up, or to zero, during the soak | Not a failure. Short of replicas for longer than `--rollout-deadline`: rolled back |
| Controller stops at any point in a restart or recovery | Resumes; no Deployment is restarted twice |
| Tag moves, then the new content's patch fails / tag moves back | The old content runs again / its patch is rolled out again |
| Namespace opts out during a rollout | Paused and its restart slots freed. Starts over after opting in again |
| A policy rejects the candidate at selection | Previous mapping restored after a minute, `RolledBack` |
| `copa.sh/fail-rollout=true` left over from an earlier back-out | Next rollout is held with a message, and continues once it's removed |
| Back-out of a tag while a digest reference of the same source keeps its patch | Tag users get the pinned source; digest users keep the patch |
| Tag moved to a new digest | New SourceImage, build and rollout; old SourceImage `Unused`; pods created in between get the last verified patch of the old digest |
| Image with no OS packages (`pause`) | `Gap`: "no OS packages detected" |
| Source without the cluster's platform (arm64-only) | `Gap` |
| Admission skipped (binding removed) | `MissedSwap` warning event and `copa_missed_swaps_total` |
| SwapList writes: stray key, alias pointed at another patched digest, `..` in path, fallback not pinned | Denied by the guard policy |
| Consumer mode | Rolls out existing verified patches; unpatched sources stay `Unpatched` with no PatchBuild |

Bugs this run found and fixed: SourceImages for sources without the cluster's platform failed validation and
stopped the inventory pass; rollouts only tracked Deployments present at creation; recovery and team back-out
ignored untracked Deployments; admission reinvocation chained swaps (tag -> pinned source -> another entry's
patch), defeating recovery; a scan with no OS reported "no fixable vulnerabilities"; forged newer revisions were
ignored silently; the guard only checked a prefix.

A later round covered the in-cluster registry, Docker Hub names, private registries, Argo CD, isolation,
multi-revision lifecycles, failure injection, other workload kinds, Copa distros, multi-platform builds, scale,
Notation with Gatekeeper and Ratify, leader election, uninstall and a consumer cluster. Results and the bugs it found are in
the sections above.
