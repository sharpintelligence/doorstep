# doorstep

A deployment engine for Argo CD homelabs. Merge to `main`, and doorstep waits for green CI, queues the deploy, pins the image digest in your GitOps repository, waits for Argo CD to roll it out, checks it is healthy, and rolls back if it is not.

## Why

On Argo CD, deploying usually means editing an image tag by hand or letting CI push it. Nothing serialises deploys of one app, waits for CI, checks the new version, or rolls back, and mutable tags make it hard to say what is running. doorstep adds those steps without taking over from Argo CD: it only writes the digest to git (optionally with the `?ref=` of the app's own manifests) and reads the `Application`.

## What you get

- Deploys from merges, gated on the CI checks you name, one at a time per app, newest commit wins.
- Digest pins in a kustomization or any YAML file, as a direct commit or a self-merged pull request.
- [Gates](docs/gates.md) before and after the pin: CI, freeze locks, deploy windows, health, soak, Prometheus queries, validation Jobs, external approvals, database backups.
- Optional [staging](docs/staging.md): each deploy runs in a temporary namespace, rendered by your own ApplicationSet, and must pass its staging gates before production is pinned.
- Retries on the same version before giving up, to tell a flaky node from a bad release.
- Manual and automatic rollback, version blocks, freeze locks, and care around releases that cannot be rolled back safely, such as database migrations ([operating.md](docs/operating.md)).
- Slack, signed webhooks and GitHub deployments; a web UI, CLI and JSON API; OIDC or GitHub sign-in with roles; Prometheus metrics.

## Requirements

- Kubernetes with Argo CD.
- Postgres 15 or newer.
- A GitHub App installed on your app and GitOps repositories.
- CI that pushes each commit's image tagged with the full commit SHA.

## Get started

1. Read [architecture](docs/architecture.md) to see where doorstep sits.
2. [Install it](docs/install.md) from the kustomize base.
3. Add your apps to [`config.yaml`](docs/configuration.md).

To try it locally against an empty database:

```sh
mise install && just build
docker run -d --rm -e POSTGRES_PASSWORD=doorstep -p 127.0.0.1:5432:5432 postgres:18-alpine
DOORSTEP_DATABASE_URL='postgres://postgres:doorstep@127.0.0.1:5432/postgres?sslmode=disable' bin/doorstep serve
```

## Documentation

- [Architecture](docs/architecture.md): how it works and where it sits
- [Installing](docs/install.md): kustomize, GitHub App, Argo CD access, sign-in
- [One GitHub App for several accounts](docs/github-app.md): permissions, what a public App shows, who can install it
- [Configuration](docs/configuration.md): every setting
- [Gates](docs/gates.md)
- [Staging](docs/staging.md): each deploy in a temporary namespace before the pin
- [Promoted apps](docs/promoted-apps.md): deploying Helm charts and third-party manifests from the GitOps repository
- [Operating](docs/operating.md): deploys, rollbacks, blocks, locks, migrations, troubleshooting
- [Self-hosting](docs/self-hosting.md): doorstep deploying itself
- [HTTP API](docs/api.md), [Notifications](docs/notifications.md), [Metrics](docs/metrics.md)
- [Decisions](docs/decisions/README.md)
- [Contributing](CONTRIBUTING.md), [Security policy](SECURITY.md), [Code of conduct](CODE_OF_CONDUCT.md)

## Images

`ghcr.io/sharpintelligence/doorstep`, `linux/amd64` and `linux/arm64`. Tagged releases are signed and attested ([verifying](CONTRIBUTING.md#verifying-a-release-image)); every commit on `main` is also pushed, unsigned, as `:<commit sha>`. Deploy by digest.

## Status

Pre-1.0 and maintained by one person for homelab use: configuration and the API may still change.

## License

Apache-2.0. See [LICENSE](LICENSE).
