# 0022: Self-hosting follows main

- Status: Accepted
- Date: 2026-12-06

## Context

doorstep should deploy its own upgrades like any other app, through the same queue, gates and history. Three facts constrain how:

- doorstep resolves `image:<full commit SHA>` for the head of `source.branch` ([ADR 0001](0001-go-and-core-design.md)) and fails a deploy whose image does not appear within the 15-minute resolve deadline.
- CI builds the multi-arch image of every commit; `release.yml` publishes signed and attested images only for version tags.
- A broken doorstep cannot roll itself back. The upgrade path must keep working when the new version is unhealthy, and there must be a way back that does not need doorstep.
- The overlay takes its manifests from `deploy/kustomize` in the doorstep repository through a remote URL with `?ref=`. A merge that changes them needs that ref moved along with the image, or the new image runs on old manifests.

## Decision

1. CI's `image` job pushes `ghcr.io/sharpintelligence/doorstep:<full commit SHA>` on every push to `main`, with `packages: write` on that job only. Pull requests build without pushing.
2. The self-hosted app follows `main` (`source.branch: main`), so every merge deploys. `image` is a required check and passes only after the push, so intake never queues a commit whose image is missing. Nothing in the engine or configuration is special to self-hosting; the staged mode a staged doorstep runs in ([ADR 0027](0027-ephemeral-staging-before-the-prod-pin.md), decision 11) is a `serve` flag set by the staging overlay.
3. Version tags and `release.yml` name versions for other installs, with signatures and attestations. A release pushes only `:vX.Y.Z`; `:<commit SHA>` is CI's alone, so every tag is immutable. Tags are not part of the project's own upgrade path. Before tagging, confirm the commit's self-deployment succeeded.
4. The example (`deploy/kustomize/examples/self-hosted`) requires the checks `check`, `lint-manifests` and `image`, flags a release that changes `internal/store/migrations/**` or carries the `Doorstep-Migration: true` trailer, waits up to 15 minutes for the sync, runs `health` and a 10-minute `soak` after the deploy, and sets `auto_rollback: true` and `gitops.pin_source_ref: true`. The last makes each pin commit set the overlay's `?ref=` to the deployed commit along with the digest ([ADR 0005](0005-pin-commits-and-trailers.md)); it is a general option, not a self-hosting one. Self-deploys can also stage the candidate before the prod pin (ADR 0027, decision 11): production doorstep stages it, and the staged copy runs in staged mode. Staging is opt-in, because a deploy with staging on fails until the staging setup exists. `examples/self-hosted-staging` holds the configuration that turns it on, with the default `staging-health` gate and a `job` gate, `staging-smoke`, whose PostSync Job checks the staged copy's health endpoints, UI and API. It renders doorstep's manifests from the deployed commit with `components/staged-doorstep`, and restores the database from the newest dump of the `backup` gate's CronJob into a throwaway Postgres in the staging namespace, because doorstep's own database is not on CloudNativePG.
5. Handover uses what exists: the base's `RollingUpdate` with `maxUnavailable: 0` and `maxSurge: 1` keeps the old pod until the new one is ready; the old pod keeps its claim, releases it on shutdown, and the new replica resumes the deployment from persisted state. A hard kill is covered by lease expiry. Tests pin both the manifest settings and the resumption.
6. The manual escape hatch is `git revert` of the pin commit, which Argo CD applies without doorstep. The operator then cancels the self-deployment and blocks the bad version so history and rollback targeting stay honest ([self-hosting.md](../self-hosting.md#escape-hatch)).
7. Self-hosting through doorstep is for the project's own install and for forks or mirrors that build their own images: intake, required checks and status mirroring need the operator's GitHub App on the source repository. Other installs upgrade by bumping `?ref=` and the digest of a release.

## Options considered

- **A `release` branch fast-forwarded by hand to tagged commits.** Rejected: every change would need a signed tag, a release workflow run and a hand-pushed branch, the ceremony doorstep exists to remove, and the project's own install would never exercise merge-to-deploy. Tried on the first homelab install and dropped.
- **Follow `main` without publishing images.** Rejected: every merge would be enqueued and fail at the resolve deadline.
- **A second, signed publishing path in CI** (cosign keyless and attestations for every `main` image). Rejected: doorstep does not verify signatures, so it adds steps without changing what is deployed.
- **A tag template in `image` or tag-based intake.** Rejected: new configuration and intake code for one app.
- **Pinning only the digest and bumping `?ref=` by hand,** flagged by a CI check or label in this repository, or by a notification naming the deploy that changed `deploy/kustomize`. Rejected: the bump stays manual and easy to miss, and the check would serve only this repository. Pinning the ref with the same writer needs nothing special to self-hosting.

## Consequences

- Every merge into `main` deploys the project's own install. The [safeguards](../self-hosting.md#what-happens-during-a-self-deploy) (staging before the prod pin, ADR 0027; rolling update, health and soak gates, automatic rollback, the pin-revert escape hatch) stand between a bad merge and a broken deployer, and `main` must change only through reviewed pull requests.
- A release in the sense of [ADR 0023](0023-one-release-schema-compatibility.md) is a deployed version, so for the project's own install every `main` commit can be one: a contract migration merges only after the expand it depends on has been deployed.
- CI images report version `ci`; the commit SHA in their build info identifies them.
- A merge that changes `deploy/kustomize` deploys on its own, behind the same gates and soak as a code change, and a rollback or a reverted pin commit restores the manifests with the image.
