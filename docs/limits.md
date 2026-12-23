# Limits

What this prototype doesn't do, or does in a way you should know about.

- **Signing:** the controller trusts an ed25519 DSSE attestation (key in a Secret). With `NOTATION=true` the
  verify Job also signs with Notation using a test certificate, which Gatekeeper with Ratify (its external data
  provider) enforces. Not Notation with a real CA or Key Vault.
- **Registry:** the in-cluster Zot runs one replica on a ReadWriteOnce volume, with a generated CA. Once patches
  roll out it's a runtime dependency for new pods. Old revisions aren't garbage-collected. No workload identity or
  ACR token exchange; accounts are htpasswd.
- **RBAC:** cluster-wide for Deployments and pods (pod `create` is needed for the dry run), narrowed by two
  ValidatingAdmissionPolicies to opted-in namespaces, dry-run pods and pod-template annotation changes. Not bound
  per namespace.
- **Policy:** configured with controller flags. There is no `PatchPolicy` resource yet.
- **What a signature means:** the verify Job found the source's layers unchanged underneath, the same image config, and a
  better scan. It doesn't compare files, so it wouldn't notice a compromised build that added a layer replacing the
  application's own files.
- **A compromised controller** can't reach nodes, or run arbitrary images in teams' namespaces by itself. It does choose
  what the verify Job checks and which registries and scanner that Job uses, so it could still get a bad patch signed.
- **NetworkPolicy:** job pods can reach the internet but not team pods or nodes. Under kindnet the API server
  stays reachable; job pods carry no token.
- **Rollouts are per reference, not per digest:** a tag and a digest reference to the same source roll out and
  back out separately. A pod that already carries a `copa.sh/swapped` annotation isn't swapped again (that's what
  stops chained swaps); the missed-swap detector flags it.
- **Rollout scope:** only Deployments are restarted. StatefulSets and DaemonSets are listed as not restarted and
  get the patch when their pods are recreated. Ineligible Deployments aren't restarted either.
- **Not exercised:** 24-hour soaks, real arm64 nodes, Flux, CRD version conversion, envtest.
- **Patched repo naming** includes the source registry host (`patched/kind-registry-5000/library/nginx`), with `:`
  written as `-`. A registry at `host:5000` and one named `host-5000` would share a path. Patches are matched by source
  digest, so neither gets the other's.
- **Consumer mode** uses every verified patch, not only ones that finished a soak in the builder cluster. Use manual
  approval in production until there's a signal for that.
- **Switching to report-only** stops builds and rollouts. Patches that were already approved stay applied, and
  `copa.sh/fail-rollout` does nothing in this mode. To go back to source images, use `hack/uninstall.sh`.
- **Adding a platform** to `PLATFORMS` rebuilds patches, but namespaces keep the patch they have until the new one rolls
  out. Its index has no image for the new platform, so pods can't start on such nodes until then.
- **A failed build** leaves the Jobs of its other platforms running until they finish or reach their deadline. They
  can't publish anything.
- **Missed-swap warnings** can be false right after a controller restart, for pods created before a patch was selected.
- **A tag that moves to content with nothing to fix** gets its new content in builder mode: the old patch is no longer
  applied to new pods. A consumer cluster doesn't scan, so it keeps the old patch until a patch of the new content exists.
- **A policy webhook that is down** while a patch is being selected delays the decision to go back until it answers
  again. Pods can't be created in that time either, if the webhook fails closed.
- **Rescans** compare the number of fixable findings. A new fix that appears just as another finding goes away isn't
  noticed until the count changes; `copa.sh/rebuild=force` builds anyway.
