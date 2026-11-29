# 0022: Self-hosting follows main

- Status: Accepted
- Date: 2026-11-28

## Context

doorstep should deploy its own upgrades like any other app, so its own changes go through the same queue, gates and history. Three facts constrain how:

- doorstep resolves `image:<full commit SHA>` for the head of `source.branch` ([ADR 0001](0001-go-and-core-design.md)), and fails a deploy whose image does not appear within the resolve deadline (15 minutes).
- CI builds the multi-arch image of every commit; `release.yml` publishes signed and attested images only for version tags.
- A broken doorstep cannot roll itself back. The upgrade path has to keep working when the new version is unhealthy, and there has to be a way back that does not need doorstep at all.

## Decision

1. CI's `image` job pushes `ghcr.io/sharpintelligence/doorstep:<full commit SHA>` on every push to `main`, with `packages: write` on that job only. Pull requests build without pushing.
2. The self-hosted app follows `main` (`source.branch: main`), so every merge deploys, exactly as for any other app. `image` is a required check and passes only after the push, so intake never queues a commit whose image is missing. No engine or configuration change is special to self-hosting.
3. Version tags and `release.yml` name versions for other installs, with signatures and attestations. A tag rebuilds `:<commit SHA>` for its commit; the rebuild differs from CI's only in version string and attestations, and digest pins are unaffected. Tags are not part of the project's own upgrade path. Before tagging, confirm that the commit's self-deployment succeeded.
4. The self-hosting example (`deploy/kustomize/examples/self-hosted`) requires the checks `check`, `lint-manifests` and `image`, flags migrations with the `Doorstep-Migration: true` commit trailer, waits up to 15 minutes for the sync, and runs `health` and a 10 minute `soak` after the deploy, with `auto_rollback: true`.
5. Handover relies on what exists: the base's `RollingUpdate` with `maxUnavailable: 0` and `maxSurge: 1` keeps the old pod until the new one is ready; the old pod keeps its claim, releases it on shutdown, and the new replica resumes the deployment from its persisted state. A hard kill is covered by lease expiry. Tests pin both the manifest settings and the resumption.
6. The manual escape hatch is `git revert` of the pin commit in the GitOps repository, which Argo CD applies without doorstep. Afterwards the operator cancels the self-deployment and blocks the bad version, so history and rollback targeting stay honest ([self-hosting.md](../self-hosting.md#escape-hatch)).
7. Self-hosting through doorstep is for the project's own install and for forks or mirrors that build their own images: intake, required checks and status mirroring need the operator's GitHub App installed on the source repository. Other installs upgrade by bumping `?ref=` and the digest of a release.

## Options considered

- **A `release` branch fast-forwarded by hand to tagged commits.** Rejected: every change would need a signed tag, a wait for the release workflow and a hand-pushed branch before doorstep deployed it, the ceremony doorstep exists to remove, and the project's own install would never exercise the merge-to-deploy path doorstep is built for. Tried on the first homelab install and dropped.
- **Follow `main` without publishing images.** Rejected: every merge would be enqueued and fail after the resolve deadline.
- **A second, signed publishing path in CI** (cosign keyless and attestations for every `main` image). Deferred: doorstep does not verify signatures, so it adds steps without changing what gets deployed. Revisit if signature verification becomes a gate.
- **A tag template in `image` or tag-based intake.** Rejected: new configuration and new intake code for one app.

## Consequences

- Every merge into `main` deploys the maintainer's install. The safeguards of [self-hosting.md](../self-hosting.md#safeguards) (rolling update, health and soak gates, automatic rollback, the pin-revert escape hatch) are what stand between a bad merge and a broken deployer, so `main` is protected by a ruleset.
- A release in the sense of [ADR 0023](0023-one-release-schema-compatibility.md) is a deployed version, and for the project's own install every `main` commit can be one: a contract migration merges only after the expand it depends on has been deployed.
- GHCR keeps one image per `main` commit; a retention policy for untagged SHA images is follow-up work.
- CI images report version `ci`; the commit SHA in their build info identifies them.
