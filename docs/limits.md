# Limits

What this prototype doesn't do, or does in a way you should know about.

## Trust

- **What a signature means:** the verify Job found the source's layers unchanged underneath, the same image config, and a
  better scan. It doesn't compare files, so it wouldn't notice a compromised build that added a layer replacing the
  application's own files.
- **A compromised controller** can't reach nodes, or run arbitrary images in teams' namespaces by itself. It does choose
  what the verify Job checks and which registries and scanner that Job uses, so it could still get a bad patch signed.
- **Signing** uses an ed25519 key in a Secret. `NOTATION=true` adds a Notation signature from a test certificate. Neither
  a real CA nor Key Vault has been tried. Before you enforce signatures, rebuild every patch that's in use
  (`copa.sh/rebuild=force`), or workloads whose patch predates signing can't scale up.
- **RBAC** is cluster-wide for Deployments and pods, narrowed by admission policies rather than bound per namespace.
- **Job pods** can reach the internet but not team pods or nodes. Under kindnet they can still reach the API server, without
  a token.

## Registry

- **Private images are skipped**, even if you supply a login. Anyone who can pull from the patched registry could read
  the copy, so only images that can be pulled without credentials are patched.
- The in-cluster Zot runs one replica on a ReadWriteOnce volume. Once patches roll out, new pods depend on it. Accounts
  are htpasswd, not workload identity.
- Old revisions aren't garbage-collected. If you add retention, keep every revision that a SwapList selects or can go back
  to.
- `host:5000` and `host-5000` share a path under `patched/`. Patches are matched by source digest, so neither gets the
  other's.

## Rollouts

- **Only Deployments are restarted.** StatefulSets and DaemonSets get the patch when their pods are recreated, and so do
  Deployments that can't be restarted safely.
- **A patch that breaks late** can reach many workloads. Until it has stayed healthy for `--healthy-for` somewhere, at most
  `--max-concurrent-restarts` workloads try it. After that, only the time pods take to become ready holds it back.
- **A tag and a digest reference** to the same source roll out and back out separately.
- **Consumer clusters** use every verified patch, not only ones that finished a soak elsewhere. Approve by hand in
  production.
- **Switching to report-only** stops builds and rollouts. Approved patches stay applied, and `copa.sh/fail-rollout` does
  nothing. `hack/uninstall.sh` goes back to source images.
- **Adding a platform** rebuilds patches, but until the new one rolls out, pods can't start on nodes of that platform.
- **A tag that moves to content with nothing to fix** gets its new content in builder mode. A consumer cluster doesn't
  scan, so it keeps the old patch until there's one of the new content.
- **A policy webhook that is down** while a patch is being selected delays the decision to go back.
- **Missed-swap warnings** can be false right after a controller restart, for pods from before a patch was selected.
- **Rescans** compare the number of fixable findings. A new fix that appears just as another finding goes away isn't
  noticed until the count changes; `copa.sh/rebuild=force` builds anyway.

## Not tried

24-hour soaks, real arm64 nodes, Flux, CRD version conversion, and whether `imageID` matches on every container runtime.
