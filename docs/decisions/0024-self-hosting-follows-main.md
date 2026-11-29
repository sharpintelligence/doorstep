# 0024: Self-hosting follows main

- Status: Accepted
- Date: 2026-11-28
- Supersedes: [0022](0022-self-hosting-through-a-release-branch.md)

## Context

[ADR 0022](0022-self-hosting-through-a-release-branch.md) had the project's own install follow a `release` branch that a maintainer fast-forwarded to tagged commits, because only version tags published images and doorstep deploys `:<commit SHA>`. It deferred publishing an image for every `main` commit as "the route to continuous self-deploys later".

The first self-hosted install (the maintainer's homelab, 2026-11-28) showed the cost: every change to doorstep needed a signed tag, a wait for the release workflow and a hand-pushed branch before doorstep would deploy it. That is a ceremony doorstep exists to remove for other apps, and it kept the project's own install off the path doorstep is built for: merge, green CI, deploy. CI already built the multi-arch image of every commit and threw it away (`push: false`).

## Decision

1. CI's `image` job pushes `ghcr.io/sharpintelligence/doorstep:<full commit SHA>` on every push to `main`, with `packages: write` on that job only. Pull requests build without pushing.
2. The self-hosted app follows `main` (`source.branch: main`). `image` is a required check and passes only after the push, so intake never queues a commit whose image is missing.
3. Version tags and `release.yml` stay as they are: they name versions for other installs, with signatures and attestations. A tag rebuilds `:<commit SHA>` for its commit, which differs from CI's build only in version string and attestations; digest pins are unaffected.
4. The `release` branch and the release-candidate dogfooding checklist are retired. Dogfooding a release means checking that its commit's self-deployment succeeded before tagging it.

## Options considered

- **Keep the release branch (0022).** Rejected: the ceremony above, for no safety the gates don't already give.
- **A second, signed publishing path in CI** (cosign keyless and attestations for every `main` image). Deferred: doorstep does not verify signatures, so it adds steps without changing what gets deployed. Revisit if signature verification becomes a gate.
- **Let the release workflow advance `release` automatically.** Rejected: still one deploy per tag, not per merge.

## Consequences

- Every merge into `main` deploys the maintainer's install. The safeguards of [self-hosting.md](../self-hosting.md#safeguards) (rolling update, health and soak gates, automatic rollback, the pin-revert escape hatch) are what stand between a bad merge and a broken deployer; protecting `main` with a ruleset matters more than protecting a release branch did.
- "One release" in [ADR 0023](0023-one-release-schema-compatibility.md) now means one deployed version, and any `main` commit can be one. A contract migration must not merge until the expand it depends on has been deployed, and its compatibility floor must cover the newest migration of the version running before it, not only the previous release tag.
- GHCR keeps one image per `main` commit. A retention policy for untagged SHA images is follow-up work.
- CI images report version `ci`; the commit SHA in their build info identifies them.
