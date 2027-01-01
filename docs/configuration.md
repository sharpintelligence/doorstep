# Configuration

Settings come from, highest first: command-line flags, `DOORSTEP_*` environment variables, the YAML file (`--config`), defaults. A variable that is set but empty counts as set. Startup reports every invalid setting at once. Apps, notification targets, Prometheus servers and `auth` exist only in the file. Durations use Go syntax (`30s`, `1h30m`).

## Server settings

| Environment variable | Flag | File key | Default | Description |
| --- | --- | --- | --- | --- |
| `DOORSTEP_CONFIG` | `--config` | | none | The YAML file. Without it doorstep runs with no apps. |
| `DOORSTEP_LISTEN_ADDR` | `--listen-addr` | `server.listen_addr` | `:8080` | UI, API and webhooks. |
| `DOORSTEP_METRICS_LISTEN_ADDR` | `--metrics-listen-addr` | `server.metrics_listen_addr` | `:9090` | `/metrics`, `/healthz`, `/readyz`. Empty serves `/metrics` on the main listener; do that only if it is not internet-facing. |
| `DOORSTEP_SHUTDOWN_DELAY` | `--shutdown-delay` | `server.shutdown_delay` | `5s` | Keep serving, not ready, after `SIGTERM`. |
| `DOORSTEP_SHUTDOWN_TIMEOUT` | `--shutdown-timeout` | `server.shutdown_timeout` | `15s` | Time for in-flight requests after the delay. Keep `terminationGracePeriodSeconds` above delay plus timeout. |
| `DOORSTEP_PUBLIC_URL` | `--public-url` | `server.public_url` | none | External base URL, such as `https://doorstep.example.com`. Needed for sign-in and for links in notifications. |
| `DOORSTEP_LOG_LEVEL` | `--log-level` | `log.level` | `info` | `debug`, `info`, `warn`, `error`. |
| `DOORSTEP_LOG_FORMAT` | `--log-format` | `log.format` | `json` | `json` or `text`. |
| `DOORSTEP_DATABASE_URL` | | | none | Postgres URL. No flag, to keep the password out of process listings. |
| `DOORSTEP_DATABASE_URL_FILE` | `--database-url-file` | `database.url_file` | none | File holding the URL. Exactly one of the two is required. |
| `DOORSTEP_GITHUB_APP_ID` | | `github.app_id` | none | App ID or Client ID. |
| `DOORSTEP_GITHUB_APP_PRIVATE_KEY_FILE` | | `github.private_key_file` | none | PEM RSA key, at least 2048 bits. |
| `DOORSTEP_GITHUB_APP_PRIVATE_KEY` | | | none | The key inline, `\n` for newlines. |
| `DOORSTEP_GITHUB_WEBHOOK_SECRET_FILE` | | `github.webhook_secret_file` | none | Enables `POST /webhooks/github`. Without it, polling only. |
| `DOORSTEP_GITHUB_WEBHOOK_SECRET` | | | none | The secret inline. |
| `DOORSTEP_GITHUB_API_URL` | | `github.api_url` | `https://api.github.com` | GitHub Enterprise Server: `https://<host>/api/v3`. |
| `DOORSTEP_POLL_INTERVAL` | | `intake.poll_interval` | `1m` | GitHub polling across all replicas; `0s` disables, otherwise at least `10s`. Each poll reads each repository once, however many apps it has, with conditional requests ([GitHub rate limit](operating.md#github-rate-limit)). |
| `DOORSTEP_ENGINE_CONCURRENCY` | | `engine.concurrency` | `4` | Deployments (of different apps) one replica runs at once, 1 to 256. |
| `DOORSTEP_REGISTRY_CREDENTIALS_FILE` | `--registry-credentials-file` | `registry.credentials_file` | none | Docker `config.json` for private registries ([below](#registry-credentials)). |
| `DOORSTEP_KUBECONFIG` | `--kubeconfig` | `kubernetes.kubeconfig` | in-cluster | Kubeconfig for reading Argo CD. `$KUBECONFIG` and `~/.kube/config` are never used. |
| `DOORSTEP_KUBE_CONTEXT` | `--kube-context` | `kubernetes.context` | `current-context` | Needs a kubeconfig. |
| `DOORSTEP_KUBE_POD_DIAGNOSTICS` | | `kubernetes.pod_diagnostics` | `false` | Read pods of a failing deploy to tell a bad node from a bad version, and end a deploy's sync wait once its new pods crash-loop for a minute ([install.md](install.md#argo-cd-access)). Never reads an app synced by `promote.sync.check`. |
| `DOORSTEP_STAGED` | `--staged` | | `false` | Staged copy of doorstep ([staging.md](staging.md)): serves the UI, API and health endpoints from the database and refuses writes with `403`. Runs no deployment worker, intake, poller, staging sweep, mirrors or notifier, and connects to no GitHub, registry, Kubernetes, Prometheus, sign-in provider or notification endpoint. |
| `DOORSTEP_LOCK_REMINDER_INTERVAL` | | `locks.reminder_interval` | `24h` | Remind about held freeze locks; `0s` disables. |

A secret given through a variable replaces the file key: setting either database variable replaces `database.url_file`, and two sources at the same level conflict. With at least one app configured, `serve` needs the GitHub App and a Kubernetes connection. It connects to Postgres, applies migrations and only then listens; on failure it exits and relies on the supervisor to restart it.

Postgres connection options are [pgx URL parameters](https://pkg.go.dev/github.com/jackc/pgx/v5/pgxpool#ParseConfig): `sslmode` (`disable`, `allow`, `prefer` (default), `require`, `verify-ca`, `verify-full`; use `verify-full` across untrusted networks), `pool_max_conns`, `connect_timeout`, `application_name`, `search_path`.

## CLI

API commands talk to a running server:

| Environment variable | Flag | Default | Description |
| --- | --- | --- | --- |
| `DOORSTEP_SERVER_URL` | `--server` | `http://127.0.0.1:8080` | Server base URL. With a token, plain `http` only to loopback. |
| `DOORSTEP_TOKEN` | | none | API token. |
| `DOORSTEP_TOKEN_FILE` | | none | File holding the token. |
| `DOORSTEP_ACTOR` | `--actor` | OS user | Who ran a local `token` or `session` command, recorded as `cli:<name>`. |

| Command | Does |
| --- | --- |
| `doorstep deploy <app> <sha> [--urgent] [--reason]` | queue a deploy of a commit on the app's branch |
| `doorstep cancel <app> <number> [--reason]` | cancel an unfinished deployment; `doorstep cancel --id <id>` names it by id |
| `doorstep rollback <app> [--to <number>] [--reason] [--confirm-migration-rollback]` | roll back ([operating.md](operating.md#rolling-back)); `--to` takes the number in the app, `7` or `#7` |
| `doorstep block <app> <digest\|sha> --reason` / `unblock` / `blocks` | manage blocks |
| `doorstep lock [<app>\|--global] --reason [--for <duration>\|--until <time>]` / `unlock` / `locks` | freeze deploys |
| `doorstep deployments <app> [--environment] [--state] [--kind] [--commit] [--digest] [--limit] [--cursor]` | history, newest first |
| `doorstep deployment <app> <number>` | one deployment with gates, events and lineage; `doorstep deployment --id <id>` names it by id |
| `doorstep queue <app>` | unfinished deployments in run order, and what the next one waits for |

A deployment's number counts per app from 1, as the web UI shows it (`blog #7`); its id is unique across apps and is what the API's `id` field, older notifications and older links carry ([api.md](api.md#deployment-numbers)). `deploy`, `cancel`, `rollback`, `blocks`, `locks`, `deployments`, `deployment` and `queue` take `-o`/`--output` `table` or `json`.

Local commands read the database or cluster directly, with the same settings as `serve`:

| Command | Does |
| --- | --- |
| `doorstep serve` | run the server |
| `doorstep migrate`, `doorstep migrate status` | apply or list migrations |
| `doorstep token create --name --role [--expires-in]` / `list` / `revoke <name>` | API tokens |
| `doorstep session list` / `revoke [--user <actor>\|--all]` | sign-in sessions |
| `doorstep config validate` | check the file |
| `doorstep argocd status <app> [--revision <sha>]` | read an app's Application |
| `doorstep image resolve <repository> <tag>` | resolve a tag with the server's registry credentials |
| `doorstep notify test <target>` | send a test notification |
| `doorstep version [--json]` | build information |

Set `--actor` or `DOORSTEP_ACTOR` for `token` and `session` commands in a container, where the OS user says nothing about who acted.

## The configuration file

Strict YAML: unknown keys are errors, one document, at most 1 MiB. Read once at startup. The smallest useful file deploys every green commit on `main` of `example-user/blog`, pinning `ghcr.io/example-user/blog:<sha>` in `apps/blog` and waiting for the Argo CD Application `argocd/blog`:

```yaml
apps:
  - name: blog
    source:
      repo: example-user/blog
    image:
      repository: ghcr.io/example-user/blog
    gitops:
      repo: example-user/homelab
      path: apps/blog
```

A complete example:

```yaml
server:
  public_url: https://doorstep.example.com
database:
  url_file: /etc/doorstep/secrets/database-url
github:
  app_id: "123456"
  private_key_file: /etc/doorstep/secrets/github-app-private-key.pem
  webhook_secret_file: /etc/doorstep/secrets/github-webhook-secret
log:
  level: info
registry:
  credentials_file: /etc/doorstep/registry/.dockerconfigjson
intake:
  poll_interval: 2m
engine:
  concurrency: 4
locks:
  reminder_interval: 12h
kubernetes:
  pod_diagnostics: true

auth:
  session_ttl: 12h
  oidc:
    issuer_url: https://auth.example.com/application/o/doorstep/
    client_id: doorstep
    client_secret_file: /etc/doorstep/secrets/oidc-client-secret
    scopes: [openid, profile, email]
  roles:
    admin:
      groups: [homelab-admins]
    deployer:
      users: [alice@example.com]

notifications:
  - name: ops
    type: slack
    webhook_url_file: /etc/doorstep/secrets/slack-webhook-url
  - name: hooks
    type: webhook
    url: https://hooks.example.com/doorstep
    secret_env: DOORSTEP_HOOKS_SECRET
    events: [deploy.succeeded, deploy.failed, deploy.rolled_back]

prometheus:
  - name: main
    url: https://prometheus.monitoring.svc:9091
    bearer_token_file: /var/run/secrets/doorstep/prometheus-token

apps:
  - name: blog
    source:
      repo: example-user/blog
      required_checks: [test]
    image:
      repository: ghcr.io/example-user/blog
    gitops:
      repo: example-user/homelab
      path: apps/blog
    pin:
      kustomize:
        image: ghcr.io/example-user/blog
    staging:
      enabled: true
      path: apps/blog-staging
    gates:
      staging:
        - type: health
          name: staging-health
        - type: job
          name: staging-smoke
          job:
            name: blog-smoke-test
    notify: [ops]

  - name: api
    source:
      repo: example-org/api
      branch: release
      required_checks: [test, lint]
    image:
      repository: ghcr.io/example-org/api
    gitops:
      repo: example-org/platform
      path: charts/api
    pin:
      yaml:
        file: values-prod.yaml
        path: image.digest
        format: digest
    deploy:
      mode: pull_request
    argocd:
      application: api
      sync_timeout: 20m
    migrations:
      paths: [db/migrations/**]
      labels: [db-migration]
      trailer: true
    retry:
      max_attempts: 2
    auto_rollback: true
    gates:
      before:
        - type: checks
        - type: lock
        - type: schedule
          timezone: Europe/London
          apply_to_rollbacks: false
          windows:
            - effect: deny
              name: weekend
              cron: "0 17 * * 5"
              duration: 63h
        - type: backup
          when: migration
          cnpg: api/api-db
          keep: 5
      after:
        - type: health
        - type: soak
          duration: 10m
        - type: prometheus
          name: error-rate
          query: sum(rate(http_requests_total{app="api",code=~"5.."}[5m])) / sum(rate(http_requests_total{app="api"}[5m]))
          condition: "< 0.05"
          interval: 1m
          initial_delay: 2m
          success_threshold: 5
          failure_threshold: 3
          baseline:
            direction: increase
            ratio: 0.2
            absolute: 0.001
        - type: job
          name: smoke
          job:
            namespace: api
            name: api-smoke-test
        - type: external
          name: e2e
          timeout: 30m
          reporters: [token:ci-api-e2e]
    notify: [ops, hooks]
```

### `apps[]`

One app is one image, or [several images built from the same commit](#several-images-from-one-commit), one place in a GitOps repository and one Argo CD Application. Model environments as separate apps (`blog-staging`, `blog-prod`). Several apps may share an Application, such as the images of one Helm chart ([below](#apps-that-share-an-application)).

| Key | Default | Description |
| --- | --- | --- |
| `name` | required | DNS label; appears in URLs, statuses and metrics. |
| `source.repo` | required | `owner/name` that builds the image. |
| `source.branch` | `main` | Merges here deploy. |
| `source.required_checks` | every check | Check runs and commit statuses that must pass ([below](#required-checks)). |
| `source.ignore_paths` | none | Extra patterns whose changes alone do not deploy ([below](#commits-that-change-nothing-deployable)). |
| `source.default_ignore_paths` | `true` | `false` drops the built-in patterns. |
| `source.deployments` | `true` | Report GitHub deployments (environment = app name). |
| `source.statuses` | `true` | Mirror gate results as commit statuses `doorstep/<app>/<phase>/<gate>`; for a promoted app, also post `doorstep/<app>/blocked` on pull requests ([promoted-apps.md](promoted-apps.md#pull-requests-and-blocks)). |
| `source.status_messages` | `false` | Use gate messages as status descriptions; anyone who can read the repository sees them. |
| `image.repository` | required | Lowercase, fully qualified, no tag (`ghcr.io/example-user/blog`). Images are tagged with the full commit SHA. |
| `images[]` | none | Instead of `image` and `pin`: 2 to 10 images built from the same commit, deployed and rolled back together ([below](#several-images-from-one-commit)). |
| `images[].repository` | required | As `image.repository`. |
| `images[].paths` | none | Directories or files the image is built from, relative to the root of `source.repo`, at most 20 and no patterns. When none of them changed, a deploy keeps the image that runs ([below](#leave-an-unchanged-image-alone)). Without it, every deploy takes the new image. |
| `images[].pin.kustomize.image`, `images[].pin.yaml.file`, `images[].pin.yaml.path`, `images[].pin.yaml.format` | as `pin` | Where the image's digest goes, under `gitops.path`. All images of an app are pinned in one file. |
| `images[].resolve_timeout` | `15m` | How long a deploy waits for the image's tag to appear in the registry, at most `6h`. |
| `gitops.repo` | required | Repository Argo CD syncs from. |
| `gitops.branch` | `main` | Branch for pins. |
| `gitops.path` | repository root | Directory of the app's manifests. |
| `gitops.pin_source_ref` | `false` | Also pin the `?ref=` of remote resources and components from `source.repo` to the deployed commit ([below](#pinning-the-source-ref)). Kustomize pins only. |
| `pin.kustomize.image` | `image.repository` | `images` entry whose `digest` is set in the kustomization in `gitops.path`. |
| `pin.yaml.file` | | YAML file under `gitops.path`. |
| `pin.yaml.path` | | Dot path to the value; numbers index lists (`spec.template.spec.containers.0.image`). |
| `pin.yaml.format` | `digest` | `digest` writes `sha256:...`; `reference` writes `repository@sha256:...`, and reads it with or without a tag (`repository:tag@sha256:...`); the next write drops the tag. |
| `promote.paths` | | Makes this a promoted app ([below](#promoted-apps)): directories or files in `source.repo` whose content is the app's version. |
| `promote.images[]` | none | Up to 10 images the same repository builds and the app runs; doorstep pins each one in the promotion ([below](#images-built-in-the-gitops-repository)). With `staging.enabled`, the staging file lists their digests ([staging.md](staging.md#promoted-apps)). |
| `promote.images[].repository` | required | Lowercase, fully qualified, no tag. Tagged with the full SHA of the newest commit that changed `paths`. |
| `promote.images[].paths` | required | Directories or files the image is built from, as for `promote.paths`. They are part of the app's version and must not cover a pin file. |
| `promote.images[].pin.path` | repository root | Directory of the pin, inside `promote.paths`. |
| `promote.images[].pin.kustomize.image`, `promote.images[].pin.yaml.file`, `promote.images[].pin.yaml.path`, `promote.images[].pin.yaml.format` | as `pin` | Where the digest goes, under `pin.path`, as for an image app's `pin`. |
| `promote.images[].pins` | none | Instead of `pin`: a list of pins, each with `path` and `kustomize` or `yaml`, for an image pinned in several places. All are written in the same promotion. |
| `promote.images[].resolve_timeout` | `15m` | How long a promotion waits for the image's tag to appear in the registry, at most `6h`. |
| `promote.sync.check` | | Sync the promoted app by a GitHub check run instead of an Argo CD Application: the full name of the apply job's check run, as GitHub shows it (`converge / apply` for a job `apply` in a reusable workflow called by a job `converge`) ([promoted-apps.md](promoted-apps.md#apps-synced-by-a-check-run)). |
| `promote.sync.timeout` | `10m` | With `promote.sync.check`, how long a promotion waits for a completed apply run. |
| `promote.after` | | Up to 10 other promoted apps, with the same `source.repo` and `source.branch`, whose promotion of the same merge must succeed before this app's starts ([promoted-apps.md](promoted-apps.md#promote-in-order)). No cycles. |
| `promote.after_timeout` | `1h` | With `promote.after`, how long a promotion waits for a named app to queue its promotion of the same commit before it fails. A named app's queued or running promotion is waited for however long it takes. |
| `deploy.mode` | `commit` | `commit` pushes to `gitops.branch`; `pull_request` opens a pull request and squash-merges it once its checks pass. |
| `deploy.max_batch` | `10` | Queued deploys collapsed into the newest, 1 to 100. |
| `argocd.application` | app name | Application to wait for. Apps that share one deploy one at a time. Not allowed with `promote.sync`. |
| `argocd.namespace` | `argocd` | Its namespace. Not allowed with `promote.sync`. |
| `argocd.sync_timeout` | `10m` | Wait for synced and healthy, per attempt. With a `job` gate, must cover the Job too. Not allowed with `promote.sync`. |
| `gates.before`, `gates.after` | `[checks]`, `[health]` (no after gate with `promote.sync`) | See [gates.md](gates.md); `[]` runs none. |
| `gates.staging` | `[{name: staging-health, type: health}]` with staging enabled | Gates run against the staging environment ([gates.md](gates.md#staging-gates)). Needs `staging.enabled`. |
| `staging.enabled` | `false` | Run each deploy in a temporary namespace before the pin ([staging.md](staging.md)). Rollbacks never stage. The app name must be at most 37 characters. For a promoted app, staging runs the merged `main` commit before the promotion ([staging.md](staging.md#promoted-apps)). |
| `staging.path` | required with staging | Staging overlay in `gitops.repo` (`source.repo` for a promoted app); must differ from `gitops.path`, and must not be or lie under any of `promote.paths`. |
| `staging.branch` | `doorstep-staging`; `doorstep-staging-images` for an app with `images`; `doorstep-staging-promoted` for a promoted app | Branch of `gitops.repo` (`source.repo` for a promoted app) that holds the staging parameter files, used by this doorstep installation only. Must not be the `gitops.branch` of any app in that repository or the `source.branch` of a promoted app in it, nor under `deploy/` or `doorstep/`. |
| `staging.timeout` | `30m` | Limit for the Application to appear, sync and pass its staging gates. |
| `retry.enabled` | `true` | Retry a deploy that does not become healthy on the same pin. |
| `retry.max_attempts` | `3` | 1 to 10, including the first. |
| `retry.backoff` | `1m` | Before the second attempt, doubling. |
| `retry.max_backoff` | `10m` | Cap. |
| `migrations.paths` | none | Path patterns, as for `source.ignore_paths`; a release that changes a matching file is flagged as not safely reversible, such as one with a database migration ([operating.md](operating.md#releases-that-cannot-be-rolled-back-safely)). |
| `migrations.labels` | none | PR labels that flag a release as not safely reversible. |
| `migrations.trailer` | `true` | Also a `Doorstep-Migration: true` line in a commit message. |
| `auto_rollback` | `false` | Roll back automatically when a deploy fails after its pin ([operating.md](operating.md#automatic-rollback)). |
| `notify` | none | Names from `notifications[]`. |

A pin target must already exist: an `images` entry with that name, or a string at the YAML path (`digest: ""` is enough). Only that value changes, plus the source refs with [`gitops.pin_source_ref`](#pinning-the-source-ref); the rest of the file is kept byte for byte. Two apps must not write the same pin. Pin commits carry `Doorstep-App`, `Doorstep-Deployment`, `Doorstep-Digest` and `Doorstep-Previous-Digest` trailers. On a protected GitOps branch, add the App to the bypass list or use `pull_request` mode; required reviews there would stall it.

#### Several images from one commit

When one repository builds several images that belong together, such as an API and a web frontend, list them under `images`:

```yaml
apps:
  - name: shop
    source:
      repo: example-user/shop
      required_checks: [test, images]
    images:
      - repository: ghcr.io/example-user/shop-api
      - repository: ghcr.io/example-user/shop-web
        resolve_timeout: 30m
    gitops:
      repo: example-user/homelab
      path: apps/shop
    migrations:
      paths: [api/migrations/**]
```

CI must build every image for every commit and tag each with the full commit SHA. A deploy resolves all of them first; if one does not appear within its `resolve_timeout`, the deploy fails and nothing is pinned. All digests are then written in one commit, or one pull request, so Argo CD never sees one without the other. The kustomization of `gitops.path` needs an `images` entry for each. With `yaml` pins, every image must name the same `file`:

```yaml
apps:
  - name: shop
    source:
      repo: example-user/shop
    images:
      - repository: ghcr.io/example-user/shop-api
        pin:
          yaml: {file: values.yaml, path: api.image.digest}
      - repository: ghcr.io/example-user/shop-web
        pin:
          yaml: {file: values.yaml, path: web.image.digest}
    gitops:
      repo: example-user/homelab
      path: charts/shop
```

The version of a deployment is the set of its images, shown as one digest computed from all of them. No registry holds that digest; the deployment page, `doorstep deployment` and the API list the real ones. A rollback restores every image and blocks the set it replaced. You can also block the digest of one image, which stops every set that contains it.

##### Leave an unchanged image alone

CI stamps the commit into an image, so its digest changes with every commit and a frontend-only merge would restart the API too. With `paths`, a deploy keeps the digest an image runs with when nothing under them changed:

```yaml
apps:
  - name: shop
    source:
      repo: example-user/shop
    images:
      - repository: ghcr.io/example-user/shop-api
        paths: [api, go.mod, go.sum, .github/workflows/images.yaml]
      - repository: ghcr.io/example-user/shop-web
        paths: [web, .github/workflows/images.yaml]
    gitops:
      repo: example-user/homelab
      path: apps/shop
```

List everything the image is built from: its sources, its Dockerfile, lock files, shared directories (in every image that uses them), what symbolic links in its directories point to, and the workflow that sets build arguments. **A file you leave out can keep a stale image running**, so leave `paths` out when you are not sure. `source.ignore_paths` does not apply here: a changed README under a listed directory brings the new image with the next deploy.

doorstep compares the commit the running image was built from with the commit being deployed. It takes the new image whenever it cannot be sure: a listed path is missing in either commit, GitHub cannot be read, what is pinned is not what last succeeded (after a failed deploy or a hand edit), the running image is blocked or its tag no longer has that digest in the registry, or this release, or any since the image was built, is [flagged as not safely reversible](operating.md#releases-that-cannot-be-rolled-back-safely), such as one with a migration. Deploying the commit an image was already built from looks its tag up again. CI must still build and tag every image for every commit. The deployment page says which commit an image that was kept was built from. To replace a kept image without changing its sources, for example after its base image was fixed, block its digest, deploy the newest commit again and remove the block. An image that never changes can also outlive a registry's retention of old tags; keep the tags of running images.

##### Change an app to several images

To move an app from `image` to `images`, first pin the new image by hand in the GitOps repository so the entry exists, then [freeze the app](operating.md#freezing-deploys) and wait until none of its deploys is unfinished. Change the configuration, wait until every replica runs with it, and lift the freeze: a replica that still has the old configuration would deploy only the one image. If the app sets `staging.branch` itself, change that too ([staging.md](staging.md#apps-with-several-images)). A rollback never crosses that change, or any later change to the list: an earlier deployment does not say what every image should be. Deploy an earlier commit instead. Add `images` only once every replica runs a release that supports it, and see [going back a release](operating.md#apps-with-several-images) before you revert doorstep itself. The design is [ADR 0030](decisions/0030-image-apps-deploy-several-images-as-one-version.md).

#### Pinning the source ref

Some overlays take their manifests from the app's own repository, such as `github.com/example-user/blog//deploy/base?ref=<sha>`. With `gitops.pin_source_ref: true`, every pin also sets `ref` to the full commit SHA of the deployment, so manifests change with the image and a rollback restores both. Every `resources` and `components` entry that is a remote URL of `source.repo` on your GitHub host is rewritten, in the same commit as the digest; other query parameters, other repositories and local paths are left alone. All URL forms kustomize accepts work (`https://`, `ssh://`, `git@host:`, with or without `//`, with or without `.git`).

At least one such entry must exist and each must already have a `ref` query parameter (`?ref=main` is enough to start); otherwise the pin fails with `ErrPinNotFound`. A change to the manifests then deploys like any other merge, behind the same gates, unless `source.ignore_paths` matches it: a merge that changes only ignored paths is skipped and its manifests wait for the next deploy, so keep the manifests directory out of `ignore_paths`. A deploy also fails verification if its source ref is reverted by hand, and a rollback treats two commits with the same digest as different versions ([operating.md](operating.md#rolling-back)). Only one app per kustomization may set it, and a `pin.yaml` app cannot.

#### Apps that share an Application

Argo CD reports sync and health for a whole Application, so apps with the same `argocd.namespace` and `argocd.application` deploy one at a time: while one of them has a deploy in flight, the others' deploys wait in `queued`. A deploy in `staging` counts as in flight, so it holds the others while it runs in its staging namespace. Once a freeze holds it before the pin, it stops holding them; when the freeze lifts it pins only while none of the others is in flight, and its `staging-lock` gate names the deployment it waits for until then. A promoted app cannot share its Application with another app. The app page's queue, the deployment page, `doorstep queue <app>` and the [API](api.md#queue-entries) name the deployment they wait for. A queued rollback of one that is ready to start goes before new deploys of the others. A deploy or rollback held in `queued` by a `before` gate, such as a closed deploy window or a pending external approval, does not hold the others, so another app may deploy while a rollback waits for its gate. Each app still has its own queue, batching, gates and `auto_rollback`.

Waiting means a failure or automatic rollback is never blamed on another app's deploy that was running at the same time.

A deploy that fails, or is cancelled after it pinned, leaves its version pinned and can leave the Application unhealthy after it finishes. Until that app is rolled back or fixed, while the Application is degraded, missing or suspended, deploys of the other apps fail as soon as their `before` gates pass (or, for an app that stages, once staging and its freeze hold release it to the pin), before its pin is written and without an automatic rollback, with a reason such as `Argo CD Application already degraded (last failure: app prometheus, deployment 42)`. Deploys and rollbacks of the app that failed still go ahead, and a progressing or unknown Application does not stop a deploy. Roll back or fix the app named in the reason, then deploy the others again. With `auto_rollback: true` on every app that shares the Application, a bad version is usually undone before the next deploy starts.

#### Promoted apps

The walkthrough, with onboarding and limits, is in [promoted-apps.md](promoted-apps.md).

An app with `promote.paths` deploys software described entirely in the GitOps repository, such as a Helm chart bumped by Renovate, instead of an image doorstep pins. `source.repo` and `source.branch` name the GitOps repository and the branch whose merges approve changes; `image`, `gitops`, `pin` and `deploy.mode` are not allowed; images the repository builds go under `promote.images`. A green merge to `source.branch` that changes a file under `promote.paths` (other than ignored files) since what the app runs is queued like any deploy, and doorstep promotes it by writing a commit to the branch `deploy/<app>` with that merge's tree, keeping `.github/workflows` as it was on the branch. The app's Argo CD Application must track `deploy/<app>` for every source; until it does, doorstep keeps the branch level with what the Application runs and queues nothing. A promotion waits for Argo CD to sync exactly that commit, then runs the after gates. If someone else writes to `deploy/<app>`, automatic promotions of the app stop and fail until an operator requests a deploy, which builds on top of that write. Paths must not include `.github/workflows`, and an image app's pin file must not lie inside a promoted app's paths; an image the GitOps repository builds itself is pinned by the promoted app instead ([below](#images-built-in-the-gitops-repository)). Rolling back writes a forward commit with the earlier tree, and `auto_rollback` applies as for image apps. `migrations` flags upgrades that cannot be rolled back safely, such as CRD changes or operator state migrations, with the same effects as for image apps, but only through the app's own changes: `migrations.paths` match only changed files under `promote.paths`, and a trailer or label counts only on a commit that changes a file under them other than ignored files ([promoted-apps.md](promoted-apps.md#upgrades-that-cannot-be-rolled-back-safely), [operating.md](operating.md#promoted-apps), [ADR 0025](decisions/0025-promoted-apps-deploy-through-forward-only-branches.md), [ADR 0026](decisions/0026-promoted-app-versions-and-blocks.md)). Add a promoted app, or turn an image app into one, only once a release that supports promoted apps has finished rolling out: a pod of an earlier release still running during the rollout would claim the app's deployments and fail them.

```yaml
apps:
  - name: ntfy
    source:
      repo: example-user/homelab
      required_checks: [lint]
    promote:
      paths: [kubernetes/apps/ntfy, kubernetes/app-baseline]
```

With `promote.sync.check`, the app has no Argo CD Application: the GitOps repository's CI applies each push to `deploy/<app>`, for example to a Docker Compose host outside the cluster, and a promotion waits for that workflow's apply check run on exactly the promotion commit instead of an Argo CD sync ([promoted-apps.md](promoted-apps.md#apps-synced-by-a-check-run), [ADR 0028](decisions/0028-promoted-compose-stacks-converge-from-their-deploy-branch.md)). doorstep creates `deploy/<app>` at the head of `source.branch` and queues merges from the start. `argocd`, `retry`, `staging` and the `health`, `soak` and `job` gates are not allowed, since they read an Application or Kubernetes objects the app does not have or retry a sync doorstep cannot observe again; use `prometheus` and `external` after gates.

```yaml
apps:
  - name: datastore
    source:
      repo: example-user/homelab
      required_checks: [lint]
    promote:
      paths: [compose/datastore]
      sync:
        check: converge / apply
        timeout: 20m
```

#### Images built in the GitOps repository

A promoted app whose image the GitOps repository itself builds (a Dockerfile under `images/`, pushed by the repository's CI on merge) lists it under `promote.images`, and doorstep pins it as part of the promotion; no second pull request copies the digest.

```yaml
apps:
  - name: worker
    source:
      repo: example-user/homelab
      required_checks: [lint]
    promote:
      paths: [kubernetes/apps/worker]
      images:
        - repository: registry.example.com/private/worker
          paths: [images/worker]
          pin:
            path: kubernetes/apps/worker
          resolve_timeout: 2h
```

For each image, a promotion of a merge either carries the digest the app runs, when no file under the image's `paths` differs from what `deploy/<app>` runs, or resolves the tag named after the newest commit at or before the merge that changed a file under `paths` and waits up to `resolve_timeout` for it to appear; a tag that never appears fails the deployment in `resolving`. Your CI must push that tag: build on every push that changes a file under `paths` and tag the image with `git log -1 --format=%H -- <paths>`, which is the pushed commit itself with squash merges. `required_checks` still apply to the merge. The promotion commit carries the merge's tree with the pin set; doorstep then writes the same pin to `source.branch` as a pin commit with its trailers, so the branch shows what runs. That commit is not a candidate, since a pin file's version ignores the digest; a hand edit of the digest alone is likewise not deployed and is overwritten by the next promotion. Give the App write access to `source.branch` (with a protected branch, add it to the bypass list). A failed write to `source.branch` is logged and written again by the next promotion. A rollback pins the digest its target's promotion commit pinned; for a target older than the deploy branch's log, the tag of its newest build commit, or, when that tag is gone, the digest its own tree pins. Rolling back an image change blocks it like any promoted change, by the files under the image's `paths`. Several promoted apps whose paths share the pin files, such as one per runner pool, may declare the same image (identical `repository`, `paths`, pins and `resolve_timeout`): each pins the same digest into its own deploy branch, the pins on `source.branch` are written once, and a rollback of one of them leaves `source.branch` showing the digest the others run; a promotion of an older merge never writes over a newer one there. If every one of them rolls back, `source.branch` keeps the newer digest until the next promotion. Adding `promote.images` to an app changes how its pin files count in the version once, so a block that holds a pin file stops holding; clear or re-create such blocks when you add the images.

With `promote.after`, a promotion of a merge waits in the queue until each named app's promotion of the same merge has ended, and goes ahead only if it succeeded or was skipped; otherwise it fails as `configuration` before writing anything and is never rolled back. A merge that changes nothing a named app runs does not wait for that app ([promoted-apps.md](promoted-apps.md#promote-in-order)).

```yaml
apps:
  - name: controller
    source:
      repo: example-user/homelab
      required_checks: [lint]
    promote:
      paths: [kubernetes/apps/controller]
  - name: workers
    source:
      repo: example-user/homelab
      required_checks: [lint]
    promote:
      paths: [kubernetes/apps/workers]
      after: [controller]
      after_timeout: 30m
```

#### Required checks

Names match check runs and commit status contexts exactly. Check runs pass on `success`, `neutral` or `skipped`; statuses on `success`. With `required_checks` empty, every check reported on the commit must pass and at least one must exist, so a repository without CI never deploys automatically. Only the branch head deploys: a newer push supersedes older commits still waiting. Anyone who can write checks or statuses on the repository can post a passing result under a required name, so grant that only to integrations you trust.

#### Commits that change nothing deployable

A green commit is not deployed when every file it changes since the app's last succeeded deployment matches an ignore pattern. It still gets a numbered deployment, in state `skipped`, with the reason, for example `No code changes since #41, which is already running. 1 file changed: README.md.`, where `#41` is the running deployment's number in that app. Nothing is pinned or synced and no gate runs. A commit that changes a file matching `migrations.paths` is never skipped, even if that file also matches an ignore pattern. Anything uncertain deploys: no earlier deployment, diverged history, an empty diff, 300 or more files, or a GitHub error. Skipped changes ship with the next deploy.

A docs-only merge that lands while a code deploy is queued or running is queued behind it, then checked again when its turn comes. If the code deploy succeeded, it ends as `skipped` without pinning; if the code deploy failed, it runs and ships that code. Manual, urgent and rollback deploys always run.

Built-in patterns: `**/*.md`, `**/*.markdown`, `docs/**`, `LICENSE`, `LICENSE.*`, `NOTICE`, `CODEOWNERS`, `.github/CODEOWNERS`, `.github/ISSUE_TEMPLATE/**`, `.github/PULL_REQUEST_TEMPLATE*`, `.gitignore`, `.gitattributes`, `.editorconfig`. Patterns are relative to the repository root, `path.Match` per segment, `**` for any number of directories. A pattern whose last segment has no glob character also covers every file below a directory it matches, so `stacks/db` and `stacks/db/**` are equivalent; `stacks/*` matches only the entries directly under `stacks`. An app whose image includes Markdown or `docs/` (a docs site, embedded prompts) should set `default_ignore_paths: false`. Skipped deployments appear in the app page's history, in `doorstep deployments <app> --state skipped` and in the API with `state=skipped`. Skips are logged as `commit changes nothing deployable`, counted in `doorstep_intake_commits_skipped_total` and announced as `deploy.skipped`, which is off by default ([ADR 0024](decisions/0024-skip-commits-that-change-nothing-deployable.md)).

### Gate settings

Each gate has `type`, an optional `name` (default: the type, unique per app across all phases; `staging-lock` is reserved) and the settings below. What each gate does is in [gates.md](gates.md). In `gates.staging`, a gate without `timeout` runs until `staging.timeout` runs out instead of using the default below.

| Gate | Settings |
| --- | --- |
| `checks` | `timeout` (`30m`) |
| `lock` | none |
| `schedule` | `windows` (required), `timezone` (`UTC`), `apply_to_rollbacks` (`false`) |
| `health` | `timeout` (`10m`) |
| `soak` | `duration` (required), `timeout` (`duration` + `10m`) |
| `prometheus` | `server`, `query`, `condition`, `interval` (`1m`), `initial_delay` (`0s`), `success_threshold` (`5`), `failure_threshold` (`3`), `no_data` (`pending` or `fail`), `baseline`, `timeout` |
| `job` | `job.namespace` (required except in `gates.staging`, where it defaults to the staging namespace), `job.name` (required), `job.logs_url`, `timeout` (`10m`) |
| `external` | `reporters`, `timeout` (`24h`), `apply_to_rollbacks` (`false`) |
| `backup` | exactly one source below, `when` (`migration` or `always`), `timeout` (`30m`), `apply_to_rollbacks` (`false`) |

`schedule` windows: `effect` (`allow` or `deny`), `cron` (five fields, local to `timezone`), `duration`, and optional `name` and `timezone`. Any active `deny` holds deploys; if `allow` windows exist, one must be active.

`prometheus` baseline: `baseline.direction` (`increase` when higher is worse, or `decrease`), `baseline.ratio` and `baseline.absolute` (allowed change; one must be above 0), `baseline.window` (`30m` before the deploy), `baseline.no_data` (`ignore` or `fail`).

`backup` sources ([gates.md](gates.md#backup)):

| Source | Description |
| --- | --- |
| `cronjob` | `<namespace>/<name>` of a CronJob to run once. |
| `cnpg` | `<namespace>/<cluster>` of a CloudNativePG cluster to back up. `keep` (`3`): how many of doorstep's completed Backups of the cluster to keep, the new one included; older ones are deleted after a run succeeds, `0` keeps all. |
| `webhook` | Your endpoint: `url` / `url_env` / `url_file`, and `secret_env` / `secret_file` (required). |

`job.logs_url` is a link template with `{app}`, `{namespace}`, `{job}`, `{uid}`, `{deployment}`, `{argocd_namespace}`, `{argocd_application}`.

`reporters` lists who may post an `external` result: `token:<name>` or `user:<provider>:<subject>`. Set it on every gate that guards production.

### `notifications[]`

| Key | Description |
| --- | --- |
| `name` | Referenced from `apps[].notify`. |
| `type` | `slack` or `webhook`. |
| `webhook_url_env` / `webhook_url_file` | Slack incoming webhook URL. |
| `url` / `url_env` / `url_file` | Webhook endpoint. Use `_env` or `_file` when the URL carries a token. |
| `secret_env` / `secret_file` | Sign webhook payloads ([notifications.md](notifications.md#webhooks)). |
| `headers` | Extra webhook request headers ([notifications.md](notifications.md#headers)). |
| `headers[].name` | Header name; not `Content-Type`, `X-Doorstep-*` or a header the HTTP client sets, such as `Host` or `Connection`. |
| `headers[].value` / `headers[].value_env` / `headers[].value_file` | Header value, set exactly one. Put tokens in `_env` or `_file`, which are re-read for each delivery; `value` is stored in the config file. Values are never logged. |
| `allow_http_auth` | Allow headers from `value_env` or `value_file` over plain `http` to a non-loopback host. |
| `events` | Subset of events; default all except `deploy.queued`, `deploy.cancelled`, `deploy.superseded`, `deploy.skipped`. |

### `prometheus[]`

| Key | Description |
| --- | --- |
| `name` | Referenced as a gate's `server`. |
| `url` | Base URL; doorstep appends `/api/v1/query`. Thanos, Mimir and VictoriaMetrics work. |
| `bearer_token_env` / `bearer_token_file` | Bearer token, re-read per request. |
| `username` with `password_env` / `password_file` | Basic auth. |
| `allow_http_auth` | Allow credentials over plain `http` to a non-loopback host. |

### `auth`

| Key | Default | Description |
| --- | --- | --- |
| `session_ttl` | `12h` | Session lifetime; roles are fixed at sign-in. |
| `default_role` | none | Role for users matching no rule; empty refuses them. |
| `roles.<role>.groups` | | OIDC group claim values, or GitHub `org` / `org/team`. |
| `roles.<role>.users` | | OIDC `sub` or verified email, or GitHub `id:<numeric id>`. |
| `oidc.issuer_url`, `oidc.client_id` | required | |
| `oidc.client_secret_env` / `oidc.client_secret_file` | required | |
| `oidc.scopes` | `[openid, profile, email, groups]` | |
| `oidc.groups_claim` | `groups` | |
| `oidc.username_claim` | `preferred_username` | Display name only. |
| `github.client_id` | required | OAuth App or the GitHub App's client. |
| `github.client_secret_env` / `github.client_secret_file` | required | |

Use one of `oidc` or `github`; both need `server.public_url`. Setup notes are in [install.md](install.md#sign-in-and-tokens).

### `delegated_merge`

Lets an external reviewer have doorstep merge pull requests into a promoted app's `source.branch`, and into the repositories and paths you list ([promoted-apps.md](promoted-apps.md#merge-through-an-approver), [api.md](api.md#delegated-merge)). Leave the section out to keep it off.

| Key | Default | Description |
| --- | --- | --- |
| `approvers` | required | API tokens that may ask for a merge, as `token:<name>`, at most 10. Each must have the role `viewer`. |
| `authors` | required | Accounts whose pull requests may be merged, as GitHub `id:<numeric id>`, at most 10. |
| `never_merge_paths` | none | Extra [patterns](#commits-that-change-nothing-deployable) of files an approver can never have merged, at most 50. |
| `default_never_merge_paths` | `true` | `false` drops the built-in patterns `.github/**` and `**/*[Dd]oorstep*/**` for files of promoted apps. Entries in `repositories` have a setting of their own. |
| `repositories` | none | [Other repositories and paths](#delegated_mergerepositories) an approver may have merged, at most 50. |

```yaml
delegated_merge:
  approvers: ["token:update-reviewer"]
  authors: ["id:29139614"]
apps:
  - name: ntfy
    source:
      repo: example-user/homelab
      required_checks: [lint]
    promote:
      paths: [kubernetes/apps/ntfy]
```

#### `delegated_merge.repositories`

Each entry allows merges of some files on one branch of a repository that is not, or not only, a promoted app's: the source repository of an image app, a repository doorstep does not deploy, or files of the GitOps repository outside every promoted app. Without an entry nothing there can be merged.

| Key | Default | Description |
| --- | --- | --- |
| `repo` | required | `owner/name`. The [GitHub App](github-app.md) must be installed on it. |
| `branch` | `main` | The branch pull requests merge into. Not a branch that doorstep writes itself, such as `deploy/<app>`. |
| `paths` | required | [Patterns](#commits-that-change-nothing-deployable) of the files that may be merged, at most 100. `**` is every file. |
| `required_checks` | required | Checks that must be green on the pull request's head. At least one. |
| `authors` | `delegated_merge.authors` | Accounts for this entry, in place of the global list. |
| `never_merge_paths` | none | More patterns that are never merged on this branch, also for promoted apps. `delegated_merge.never_merge_paths` applies here too. |
| `default_never_merge_paths` | `true` | `false` lets this entry's `paths` include files that the built-in patterns `.github/**` and `**/*[Dd]oorstep*/**` protect. It applies to this entry only, and the global setting does not change it. |
| `notify` | none | [Notification targets](notifications.md) for `merge.misplaced`, in addition to those of the apps with this `source.repo`. |

```yaml
delegated_merge:
  approvers: ["token:update-reviewer"]
  authors: ["id:29139614"]
  repositories:
    - repo: acme/shop
      paths: [go.mod, go.sum, Dockerfile]
      required_checks: [test]
      authors: ["id:29139614", "id:49699333"]
    - repo: example-user/homelab
      paths: [mise.toml, mise.lock]
      required_checks: [lint]
apps:
  - name: shop
    source:
      repo: acme/shop
      required_checks: [test, image]
    image:
      repository: ghcr.io/acme/shop
    gitops:
      repo: example-user/homelab
      path: apps/shop
    pin:
      kustomize:
        image: ghcr.io/acme/shop
  - name: ntfy
    source:
      repo: example-user/homelab
      required_checks: [lint]
    promote:
      paths: [kubernetes/apps/ntfy]
```

- Every file a pull request changes must be covered by a promoted app or an entry. When several cover it, all their rules apply: each one's checks must be green, each one must allow the author, and a path that one of them protects stays protected.
- Several entries may name the same repository and branch, for example because a check runs only for some paths.
- **A file that no promoted app covers has no queue and no gates.** In a GitOps repository, leave out what Argo CD deploys straight from the branch, such as the manifests in an image app's `gitops.path`. The file doorstep writes an image app's pin to is always protected.
- The merge commit contains the name of the approver's token, its reason, its policy version and its evidence link. In a public repository everyone can read them.

### Secrets in the file

The file never holds a secret. Keys ending in `_env` name an environment variable and keys ending in `_file` an absolute path; files are re-read on use where noted.

## Registry credentials

Public images need nothing. For private ones, point `registry.credentials_file` at a Docker `config.json` with inline credentials (a `kubernetes.io/dockerconfigjson` Secret works as is). Credential helpers are not run. Keys may include a path prefix to use one token per owner (`ghcr.io/other-owner`); the longest match wins, and credentials never go to another host. The file is re-read on every resolve. Registries are reached over HTTPS; plain HTTP is tried only for loopback and private addresses, and sends credentials too, so use it only on a trusted network.
