# Security policy

## Supported versions

| Version | Receives security fixes |
| --- | --- |
| Before 1.0 | `main`, and the latest tagged release once one exists. Fixes are not backported. |
| From 1.0 | The latest minor release. |

## Reporting a vulnerability

Report privately through GitHub: **Security** tab, **Report a vulnerability**, or <https://github.com/sharpintelligence/doorstep/security/advisories/new>. Do not open a public issue, pull request or discussion.

Include:

- the doorstep version, commit or image digest;
- the configuration involved, with secrets removed;
- steps to reproduce, or a proof of concept;
- the impact: what an attacker gains and needs first.

## What to expect

One maintainer, so these are best-effort targets:

- an acknowledgement within 7 days;
- coordinated disclosure through a GitHub Security Advisory, fix released first;
- credit in the advisory if you want it.

There is no bug bounty.

## Scope

In scope: the `doorstep` binary, the container image, `deploy/kustomize` and the release workflow. For example:

- authentication or role bypass, including API token and session handling;
- CSRF protection bypass in the web UI;
- GitHub webhook signature bypass;
- secrets disclosed in logs, errors, API responses or the UI;
- writes outside the configured GitOps repository and paths, or any write to Argo CD or the cluster other than the Jobs and CloudNativePG Backups a `backup` gate starts from its named CronJob or cluster, and deleting older completed Backups doorstep itself created for that cluster;
- a signed image or attestation that does not verify.

Out of scope: vulnerabilities in Argo CD, GitHub, Postgres or other software doorstep talks to (report upstream), and misconfiguration the docs warn against.

## Background

- [Security posture](docs/architecture.md#what-it-touches): trust boundaries.
- [Authentication and roles](docs/install.md#sign-in-and-tokens): sign-in, tokens, roles.
- [Verifying an image](CONTRIBUTING.md#verifying-a-release-image): signatures and attestations.
