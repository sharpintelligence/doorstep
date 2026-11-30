# Configuration

## Precedence

The first source that sets a value wins:

1. command-line flags
2. environment variables (prefix `DOORSTEP_`)
3. the YAML [configuration file](#configuration-file) (`--config` / `DOORSTEP_CONFIG`)
4. built-in defaults

A variable that is set but empty counts as set and is validated. Startup reports every invalid setting in one error.

A secret with several sources is resolved as a whole. Any flag or variable for the database URL replaces `database.url_file`; `DOORSTEP_GITHUB_APP_PRIVATE_KEY` or `_FILE` replaces `github.private_key_file`; `DOORSTEP_GITHUB_WEBHOOK_SECRET` or `_FILE` replaces `github.webhook_secret_file`. Two sources at the same level conflict: setting both database variables is an error.

Apps, notification targets, Prometheus servers and `auth` exist only in the configuration file.

## Environment variable index

The CLI client variables apply to every command that calls the API.

| Variable | Defined in |
| --- | --- |
| `DOORSTEP_CONFIG` | [`doorstep serve`](#doorstep-serve) |
| `DOORSTEP_LISTEN_ADDR` | [`doorstep serve`](#doorstep-serve) |
| `DOORSTEP_METRICS_LISTEN_ADDR` | [`doorstep serve`](#doorstep-serve) |
| `DOORSTEP_SHUTDOWN_DELAY` | [`doorstep serve`](#doorstep-serve) |
| `DOORSTEP_SHUTDOWN_TIMEOUT` | [`doorstep serve`](#doorstep-serve) |
| `DOORSTEP_PUBLIC_URL` | [`doorstep serve`](#doorstep-serve) |
| `DOORSTEP_LOG_LEVEL` | [`doorstep serve`](#doorstep-serve) |
| `DOORSTEP_LOG_FORMAT` | [`doorstep serve`](#doorstep-serve) |
| `DOORSTEP_KUBECONFIG` | [`doorstep serve`](#doorstep-serve) |
| `DOORSTEP_KUBE_CONTEXT` | [`doorstep serve`](#doorstep-serve) |
| `DOORSTEP_KUBE_POD_DIAGNOSTICS` | [`doorstep serve`](#doorstep-serve) |
| `DOORSTEP_LOCK_REMINDER_INTERVAL` | [`doorstep serve`](#doorstep-serve) |
| `DOORSTEP_POLL_INTERVAL` | [`doorstep serve`](#doorstep-serve) |
| `DOORSTEP_DATABASE_URL_FILE` | [`doorstep serve`](#doorstep-serve) |
| `DOORSTEP_DATABASE_URL` | [Database](#database) |
| `DOORSTEP_REGISTRY_CREDENTIALS_FILE` | [Registry credentials](#registry-credentials) |
| `DOORSTEP_GITHUB_APP_ID` | [GitHub App](#github-app) |
| `DOORSTEP_GITHUB_APP_PRIVATE_KEY` | [GitHub App](#github-app) |
| `DOORSTEP_GITHUB_APP_PRIVATE_KEY_FILE` | [GitHub App](#github-app) |
| `DOORSTEP_GITHUB_API_URL` | [GitHub App](#github-app) |
| `DOORSTEP_GITHUB_WEBHOOK_SECRET` | [GitHub App](#github-app) |
| `DOORSTEP_GITHUB_WEBHOOK_SECRET_FILE` | [GitHub App](#github-app) |
| `DOORSTEP_ENGINE_CONCURRENCY` | [Engine](#engine) |
| `DOORSTEP_SERVER_URL` | [`doorstep lock`, `unlock` and `locks`](#doorstep-lock-unlock-and-locks) |
| `DOORSTEP_TOKEN` | [`doorstep lock`, `unlock` and `locks`](#doorstep-lock-unlock-and-locks) |
| `DOORSTEP_TOKEN_FILE` | [`doorstep lock`, `unlock` and `locks`](#doorstep-lock-unlock-and-locks) |
| `DOORSTEP_ACTOR` | [`doorstep token`](#doorstep-token) |

`DOORSTEP_TEST_DATABASE_URL` and `DOORSTEP_TEST_REQUIRE_DATABASE` are test-only ([development.md](development.md#integration-tests)). Names such as `DOORSTEP_HOOKS_SECRET` in examples are secret references you choose, not settings.

## `doorstep serve`

| Flag | Environment variable | Default | Description |
| --- | --- | --- | --- |
| `--config` | `DOORSTEP_CONFIG` | none | YAML configuration file. Optional: without it doorstep runs with defaults and no apps, and warns `no apps configured`. Set but empty is an error. |
| `--listen-addr` | `DOORSTEP_LISTEN_ADDR` | `:8080` | Main HTTP listener, `host:port`; numeric port, `0` picks a free one. |
| `--metrics-listen-addr` | `DOORSTEP_METRICS_LISTEN_ADDR` | `:9090` | Listener for `/metrics`, which is served only there. Must differ from `--listen-addr`. Empty serves `/metrics` on the main listener; only do that if the main listener is not internet-facing. See [metrics.md](metrics.md). |
| `--shutdown-delay` | `DOORSTEP_SHUTDOWN_DELAY` | `5s` | After `SIGINT`/`SIGTERM`, keep serving with `/readyz` reporting `shutting_down` for this long so load balancers stop routing. `0s` disables; not negative. |
| `--shutdown-timeout` | `DOORSTEP_SHUTDOWN_TIMEOUT` | `15s` | How long in-flight requests may run after the delay. Positive. |
| `--public-url` | `DOORSTEP_PUBLIC_URL` | empty | External base URL, such as `https://doorstep.example.com`. Notifications and GitHub deployment statuses link to `<public url>/deployments/<id>`; without it they carry no link. Required by sign-in. Absolute `http`/`https` URL with a host, no user info, query or fragment. See [notifications.md](notifications.md#links). |
| `--log-level` | `DOORSTEP_LOG_LEVEL` | `info` | `debug`, `info`, `warn` or `error`. Probes, `/metrics`, `/static/` and web UI polls (`HX-Request: true` GETs) log at `debug`. |
| `--log-format` | `DOORSTEP_LOG_FORMAT` | `json` | `json` or `text`, to stderr. |
| | `DOORSTEP_DATABASE_URL` | none | Postgres URL; see [Database](#database). |
| `--database-url-file` | `DOORSTEP_DATABASE_URL_FILE` | none | File holding the Postgres URL; see [Database](#database). |
| `--registry-credentials-file` | `DOORSTEP_REGISTRY_CREDENTIALS_FILE` | empty (anonymous) | Docker `config.json` with registry credentials; see [Registry credentials](#registry-credentials). `serve` refuses to start if it is unreadable or malformed. |
| `--kubeconfig` | `DOORSTEP_KUBECONFIG` | empty (in-cluster) | Kubeconfig used to read Argo CD Applications. Empty uses the pod's ServiceAccount; `$KUBECONFIG` and `~/.kube/config` are never used. Supported subset: [argocd.md](argocd.md#connecting-to-the-cluster). |
| `--kube-context` | `DOORSTEP_KUBE_CONTEXT` | kubeconfig's `current-context` | Requires a kubeconfig. |
| | `DOORSTEP_KUBE_POD_DIAGNOSTICS` | `false` | `true` lists the pods of a deploy that did not become healthy, to tell a flaky node from a bad version before [retrying](engine.md#retry-before-rollback). Needs `list` on `pods`: apply the [pod-diagnostics component](install.md#pod-diagnostics). Accepts `true`, `false`, `1`, `0`. |
| | `DOORSTEP_LOCK_REMINDER_INTERVAL` | `24h` | When a held freeze lock triggers a reminder, and how often it repeats. `0s` disables reminders (expired locks are still cleaned up); otherwise at least `1m`. See [locks.md](locks.md#reminders). |
| | `DOORSTEP_POLL_INTERVAL` | `1m` | GitHub polling interval; see [Intake](#intake). |

Durations use Go syntax (`30s`, `1m`). Everything except `--config` and `DOORSTEP_DATABASE_URL` can also be set in the file ([Runtime settings](#runtime-settings)).

With at least one app configured, `serve` requires the [GitHub App](#github-app) and a Kubernetes connection and exits at startup naming what is missing. Without apps the [engine](engine.md) is idle and neither is needed.

On start, `serve` connects to Postgres (10 second limit), applies pending migrations, then opens its listener. Any failure exits non-zero without retrying; let the supervisor's restart backoff wait for the database. `/readyz` includes a `postgres` check.

A second signal during shutdown exits immediately. Keep `terminationGracePeriodSeconds` above shutdown delay plus shutdown timeout.

```sh
DOORSTEP_LOG_FORMAT=text doorstep serve --listen-addr 127.0.0.1:9000 --log-level debug
```

## Database

`serve` and `migrate` need the Postgres URL from exactly one source; both or neither is an error.

| Flag | Environment variable | Description |
| --- | --- | --- |
| | `DOORSTEP_DATABASE_URL` | The URL, such as `postgres://doorstep:secret@db:5432/doorstep?sslmode=verify-full`. No flag, so the password stays out of process listings. |
| `--database-url-file` | `DOORSTEP_DATABASE_URL_FILE` | File containing the URL, such as a mounted Secret. Whitespace is trimmed; empty is an error. The flag replaces either variable. |

The file can name only the URL file (`database.url_file`), never the URL. The URL is never logged.

Connection settings are standard [pgx parameters](https://pkg.go.dev/github.com/jackc/pgx/v5/pgxpool#ParseConfig) in the URL query:

| Parameter | Default | Description |
| --- | --- | --- |
| `sslmode` | `prefer` | `disable`, `allow`, `prefer`, `require`, `verify-ca` or `verify-full`; anything else fails startup. Use `verify-full` (with `sslrootcert`) across untrusted networks. |
| `pool_max_conns` | larger of 4 and CPU count | Per process. |
| `connect_timeout` | none | Seconds per attempt. |
| `application_name` | `doorstep` | Shown in `pg_stat_activity`. |
| `search_path` | server default | Schema for doorstep's tables. |

Postgres 15 or newer. Privileges and schema: [database.md](database.md).

## `doorstep migrate`

Applies pending migrations, printing one line each (or `no pending migrations`), and exits. Optional, since `serve` does the same on start; use it to migrate from a job before rolling out. Migrations are forward-only; the previous release keeps working on a migrated database ([database.md](database.md#compatibility-across-one-release)).

`doorstep migrate status` lists every migration the binary knows:

```
VERSION  STATE    APPLIED AT            NAME
1        applied  2026-11-23T10:00:00Z  00001_initial_schema.sql
2        applied  2026-11-23T10:00:00Z  00002_queue_notify.sql
3        pending  -                     00003_lock_scope_and_events.sql
```

Both take `--config`, `--database-url-file`, `--log-level`, `--log-format` and their variables, and read only `log` and `database` from the file. Concurrent runs are serialised by an advisory lock per schema. If the database schema is newer than the binary, `migrate` and `serve` run in one-release compatibility mode when the database's compatibility floor allows it (apply nothing, log a warning) and fail otherwise; `migrate status` prints the same notice above the table ([database.md](database.md#migrations)).

## GitHub App

Optional as a group: with none set, `serve` runs without GitHub. Once the App ID or a key is set, the App ID and exactly one key source are required. No flags, and the file names only key and secret files, so secrets stay out of process listings and the file. Creating and rotating the App: [github-app.md](github-app.md).

| Environment variable | File key | Default | Description |
| --- | --- | --- | --- |
| `DOORSTEP_GITHUB_APP_ID` | `github.app_id` | unset | Numeric App ID or Client ID (JWT issuer). No whitespace. |
| `DOORSTEP_GITHUB_APP_PRIVATE_KEY_FILE` | `github.private_key_file` | unset | RSA private key, at least 2048 bits, PEM in PKCS #1 (as GitHub downloads it) or PKCS #8. |
| `DOORSTEP_GITHUB_APP_PRIVATE_KEY` | none | unset | The key inline; literal `\n` becomes a newline. Conflicts with the `_FILE` form. |
| `DOORSTEP_GITHUB_WEBHOOK_SECRET_FILE` | `github.webhook_secret_file` | unset | Webhook secret. Setting it mounts `POST /webhooks/github`; without it doorstep relies on polling. Requires the App. See [github-app.md](github-app.md#webhooks). |
| `DOORSTEP_GITHUB_WEBHOOK_SECRET` | none | unset | The secret inline. Conflicts with the `_FILE` form. |
| `DOORSTEP_GITHUB_API_URL` | `github.api_url` | `https://api.github.com` | REST root; for GitHub Enterprise Server `https://<host>/api/v3`. `https` unless loopback; no user info, query or fragment. Validated even without an App. |

Key and secret are read once at startup (secret: one trailing newline trimmed, at most 64 KiB); missing, unreadable, malformed or empty stops startup, and rotation needs a restart. Values are redacted wherever configuration is printed.

## Intake

New commits arrive by webhook (when a webhook secret is set) and by a poller (when the App and at least one app are configured). Intake is idempotent, so both run together. What a poll does: [github-app.md](github-app.md#polling).

| Environment variable | File key | Default | Description |
| --- | --- | --- | --- |
| `DOORSTEP_POLL_INTERVAL` | `intake.poll_interval` | `1m` | Time between poll cycles across all replicas. `0s` disables polling; otherwise at least `10s`. Only the replica that claims a cycle in Postgres runs it. |

`serve` logs `github webhooks enabled`, `github webhooks disabled, polling only`, `github polling disabled, webhooks only`, or warns when both are off. After an app is added or after downtime, the first cycle tracks the current branch head and deploys it once green.

## Engine

Each replica runs one [engine](engine.md#running) worker pool.

| Environment variable | File key | Default | Description |
| --- | --- | --- | --- |
| `DOORSTEP_ENGINE_CONCURRENCY` | `engine.concurrency` | `4` | Deployments (each of a different app) one replica works on at once, `1` to `256`. A slot is held while pinning and while Argo CD syncs (up to `argocd.sync_timeout` per [retry attempt](#retries)); retry pauses release it. Set it to at least the apps you expect to deploy at once divided by replicas. |

## `doorstep image resolve`

```sh
doorstep image resolve <repository> <tag> [--registry-credentials-file PATH] [--config PATH]
```

Prints the digest a tag points at, using the server's registry client and credentials. Use it to check registry access before wiring up an app.

```sh
$ doorstep image resolve ghcr.io/owner/app 0123456789abcdef0123456789abcdef01234567
sha256:9b2c...
```

- `<repository>` has no tag or digest; Docker Hub short names are normalised (`nginx` is `index.docker.io/library/nginx`).
- `<tag>` is required; nothing defaults to `latest`.
- A multi-arch image resolves to its index digest.
- Credentials come from `--registry-credentials-file`, `DOORSTEP_REGISTRY_CREDENTIALS_FILE` or `registry.credentials_file`; otherwise anonymous.

Exit 1 with `image not found`, `registry denied access` (wrong credentials, or a private GHCR/Docker Hub repository that does not exist), `invalid image reference`, or a transport error.

## Registry credentials

Anonymous registries need nothing. For private images, point `DOORSTEP_REGISTRY_CREDENTIALS_FILE` (or `--registry-credentials-file`, or `registry.credentials_file`) at a Docker `config.json`:

```json
{
  "auths": {
    "ghcr.io": { "auth": "cm9ib3Q6Z2hwX2V4YW1wbGU=" },
    "ghcr.io/other-owner": { "username": "other-bot", "password": "ghp_other" },
    "https://index.docker.io/v1/": { "username": "me", "password": "dckr_pat_example" },
    "registry.example.com:5000": { "registrytoken": "a-bearer-token" }
  }
}
```

Each entry has one of `auth` (base64 `username:password`; wins over the pair), `username` and `password`, `identitytoken` (OAuth2 refresh token) or `registrytoken` (bearer token). Other fields are ignored, and credential helpers and stores are never run, so a `docker login` file works only if credentials are inline. An entry without a usable credential, bad base64, an empty username or password, or two keys for the same registry invalidates the file.

The file is re-read on every resolve, so rotation needs no restart. `serve` also reads it at startup and logs the entry count.

### Kubernetes

The file has the shape of a `kubernetes.io/dockerconfigjson` Secret's `.dockerconfigjson`, so an existing `imagePullSecret` works:

```sh
kubectl create secret docker-registry doorstep-registry \
  --docker-server=ghcr.io --docker-username=robot --docker-password="$GHCR_TOKEN"
```

The [registry-credentials component](install.md#registry-credentials) mounts that Secret and sets `DOORSTEP_REGISTRY_CREDENTIALS_FILE`.

### Matching

Keys are normalised: scheme and trailing slashes removed, a bare `/v1/` or `/v2/` path removed, host lowercased. `docker.io`, `index.docker.io` and `registry-1.docker.io` are one registry.

A key is a host with an optional repository path prefix; the longest key matching whole path segments wins. In the example, `ghcr.io/other-owner/app` uses `ghcr.io/other-owner`, `ghcr.io/owner/app` uses `ghcr.io`, and `ghcr.io/other-owner-2/app` does not match `ghcr.io/other-owner`. That is how to use one token per GHCR owner. No wildcards. Without a match the request is anonymous; credentials never go to another host.

For GHCR, use a token with `read:packages`.

### Transport

Registries are reached over HTTPS. Plain HTTP is tried as a fallback only for `127.0.0.1`, `::1`, `localhost:<port>`, `*.localhost` and RFC 1918 addresses; everything else, including `.local` and cluster DNS names, is HTTPS only, with no override. For a private CA, add it to the trust store (`SSL_CERT_FILE` or `SSL_CERT_DIR`). `HTTPS_PROXY`, `HTTP_PROXY` and `NO_PROXY` are honoured.

**Warning:** the HTTP fallback also sends credentials. Anyone who can block port 443 on the path can force it and read the `Authorization` header. Configure credentials for such a registry only over a trusted network, or serve it over HTTPS under a host name outside the list above.

## `doorstep lock`, `unlock` and `locks`

```sh
doorstep lock blog --reason "database migration" --for 2h
doorstep lock --global --reason "holiday freeze" --until 2027-01-02T09:00:00Z
doorstep locks
doorstep unlock blog
doorstep unlock --global
```

Clients of the [lock API](locks.md#api). `lock` freezes one app, or all with `--global`; `--reason` is required; `--for` (duration) or `--until` (RFC 3339) sets an expiry. `locks` prints a table, or JSON with `--output json` (`-o json`). Semantics: [locks.md](locks.md).

Every API client command uses these settings:

| Flag | Environment variable | Default | Description |
| --- | --- | --- | --- |
| `--server` | `DOORSTEP_SERVER_URL` | `http://127.0.0.1:8080` | Server base URL (main listener), `http` or `https`, optional path prefix, no user info, query or fragment. With a token, plain `http` is refused except to loopback. |
| | `DOORSTEP_TOKEN` | none | API token, sent as a bearer token. No flag, to keep it out of process listings and history. |
| | `DOORSTEP_TOKEN_FILE` | none | File holding the token (trimmed, at most 64 KiB). Conflicts with `DOORSTEP_TOKEN`. |

The server derives the actor from the token. Requests time out after 30 seconds, redirects are not followed, and responses over 1 MiB are rejected. A refused request prints the server's message (`doorstep: blog is already locked by token:ops: database migration`) and exits 1.

## `doorstep rollback`, `block`, `unblock` and `blocks`

```sh
doorstep rollback blog
doorstep rollback blog --to 41 --reason "checkout errors" -o json
doorstep rollback blog --to 41 --confirm-migration-rollback
doorstep blocks blog
doorstep block blog sha256:4f1c... --reason "leaks memory"
doorstep unblock blog 0123456789abcdef0123456789abcdef01234567
```

Clients of the [rollback and block API](rollback.md#api). `rollback` queues a rollback to the previous good version, or to the successful deployment given by `--to`, and blocks the version it replaces; `--reason` is recorded on the block. Crossing a release flagged as containing migrations needs `--confirm-migration-rollback` ([rollback.md](rollback.md#confirmation)). `block` takes a digest or full commit SHA and requires `--reason`; `unblock` clears matching blocks; `blocks` lists active ones (`-o json` for JSON).

## `doorstep deploy` and `cancel`

```sh
doorstep deploy blog 3f1c0d9e8b7a6f5e4d3c2b1a09f8e7d6c5b4a392
doorstep deploy blog 3f1c0d9e8b7a6f5e4d3c2b1a09f8e7d6c5b4a392 --urgent --reason "checkout hotfix" -o json
doorstep cancel 42 --reason "wrong commit"
```

Clients of the [manual deploy and cancel API](api.md#manual-deploys-and-cancellation); need the `deployer` role. `deploy` queues a full 40-character SHA reachable from the app's branch; `--urgent` jumps the queue; `--reason` goes to the audit log. If that commit is already queued or running, it prints that deployment. `cancel` cancels an unfinished deployment; its `--reason` goes on the deployment's event and the audit row.

## `doorstep deployments` and `deployment`

```sh
doorstep deployments blog
doorstep deployments blog --environment prod --state succeeded --limit 1
doorstep deployments blog --kind rollback -o json
doorstep deployments blog --digest sha256:3b7f0c1d5e9a2b4c6d8e0f1a3b5c7d9e1f2a4b6c8d0e2f4a6b8c0d2e4f6a8b0c
doorstep deployments blog --cursor 42
doorstep deployment 42
```

Clients of the [deploy history API](api.md#deploy-history); need the `viewer` role. `deployments` lists an app's deploys and rollbacks, newest first; `deployment` shows one with its lineage.

| Flag (`deployments`) | Meaning |
| --- | --- |
| `--environment` | only this environment |
| `--state` | only these states; repeat or comma-separate |
| `--kind` | `deploy` or `rollback`; repeat or comma-separate |
| `--commit` | full 40-character SHA |
| `--digest` | `sha256:` and 64 hex characters |
| `--limit` | 1 to 200, default 50 |
| `--cursor` | the previous page's `next_cursor` |
| `-o`, `--output` | `table` (default) or `json` |

One page per invocation. When more exist, `more deployments: rerun with --cursor <n>` goes to stderr; scripts can loop on `next_cursor` with `-o json`. Malformed filters fail before any request.

`deployment <id>` prints a header (`deployment 42: deploy of blog (prod) succeeded`), the lineage (trigger, requester, `repository@sha`, image, digest and previous digest, GitOps commit, Argo CD revision, rollback/retry/superseded links, migration flag, failure reason, times), then `GATES`, `EVENTS`, `ROLLBACKS` and `RETRIES`. Control characters in external text are replaced with spaces. Event data and gate evidence appear only with `-o json`, which prints the API response unchanged.

## `doorstep version`

Prints release version, VCS commit, commit time and Go version; `--json` for JSON. The version is set at build time (`DOORSTEP_VERSION=v1.2.3 just build`), otherwise `dev`.

## Configuration file

`doorstep serve --config /etc/doorstep/config.yaml` (or `DOORSTEP_CONFIG`) reads one YAML file with runtime settings, sign-in, notification targets, Prometheus servers and apps. `migrate`, `token` and `image resolve` read the runtime settings they need from it. It is read once at startup: change it and restart. The [kustomize base](install.md#configuration) hashes the ConfigMap name, so a change rolls the Deployment.

Parsing is strict:

- unknown keys are errors, with line numbers;
- exactly one YAML document, at most 1 MiB;
- an empty file is valid (no apps);
- durations need a unit (`30s`, `1h30m`);
- keys are `snake_case`.

Every validation problem is reported at once, prefixed with its location:

```text
doorstep: invalid configuration: apps[1] (blog): gitops.path: must be relative to the repository root
apps[1] (blog): notify[0]: unknown notification "pager"
```

The smallest useful file:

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

This deploys every green commit on `main` of `example-user/blog`: it resolves `ghcr.io/example-user/blog:<full SHA>` to a digest, sets it on the kustomize `images` entry of that name in `apps/blog` on `main` of `example-user/homelab`, and waits for Argo CD Application `argocd/blog` to sync that commit and be healthy.

### Runtime settings

Each key is overridden by its variable and flag ([Precedence](#precedence)); values and validation are the same.

| Key | Flag | Environment variable |
| --- | --- | --- |
| `server.listen_addr` | `--listen-addr` | `DOORSTEP_LISTEN_ADDR` |
| `server.metrics_listen_addr` | `--metrics-listen-addr` | `DOORSTEP_METRICS_LISTEN_ADDR` |
| `server.shutdown_delay` | `--shutdown-delay` | `DOORSTEP_SHUTDOWN_DELAY` |
| `server.shutdown_timeout` | `--shutdown-timeout` | `DOORSTEP_SHUTDOWN_TIMEOUT` |
| `server.public_url` | `--public-url` | `DOORSTEP_PUBLIC_URL` |
| `log.level` | `--log-level` | `DOORSTEP_LOG_LEVEL` |
| `log.format` | `--log-format` | `DOORSTEP_LOG_FORMAT` |
| `database.url_file` | `--database-url-file` | `DOORSTEP_DATABASE_URL_FILE` or `DOORSTEP_DATABASE_URL` |
| `github.app_id` | none | `DOORSTEP_GITHUB_APP_ID` |
| `github.private_key_file` | none | `DOORSTEP_GITHUB_APP_PRIVATE_KEY_FILE` or `DOORSTEP_GITHUB_APP_PRIVATE_KEY` |
| `github.api_url` | none | `DOORSTEP_GITHUB_API_URL` |
| `github.webhook_secret_file` | none | `DOORSTEP_GITHUB_WEBHOOK_SECRET_FILE` or `DOORSTEP_GITHUB_WEBHOOK_SECRET` |
| `registry.credentials_file` | `--registry-credentials-file` | `DOORSTEP_REGISTRY_CREDENTIALS_FILE` |
| `locks.reminder_interval` | none | `DOORSTEP_LOCK_REMINDER_INTERVAL` |
| `kubernetes.kubeconfig` | `--kubeconfig` (`serve`, `argocd status`) | `DOORSTEP_KUBECONFIG` |
| `kubernetes.context` | `--kube-context` (`serve`, `argocd status`) | `DOORSTEP_KUBE_CONTEXT` |
| `kubernetes.pod_diagnostics` | none | `DOORSTEP_KUBE_POD_DIAGNOSTICS` |
| `intake.poll_interval` | none | `DOORSTEP_POLL_INTERVAL` |
| `engine.concurrency` | none | `DOORSTEP_ENGINE_CONCURRENCY` |

A present key applies even when zero: `shutdown_delay: 0s` disables the delay, `metrics_listen_addr: ""` serves `/metrics` on the main listener.

### `auth`

Sign-in with one identity provider and its role mapping. Without `oidc` or `github`, only API tokens work, `/auth/*` is not mounted, and `session_ttl`, `default_role` and `roles` are rejected. A provider requires [`server.public_url`](#doorstep-serve). Roles, flow and provider setup: [authentication.md](authentication.md).

| Key | Default | Description |
| --- | --- | --- |
| `session_ttl` | `12h` | Absolute session lifetime, `5m` to `720h`; not extended by activity. Roles are fixed at sign-in, so this bounds how long a role change takes. |
| `default_role` | none | Role for a user matching no `roles` entry: `viewer`, `deployer` or `admin`. Empty refuses them. |
| `roles.<role>.groups` | none | Groups granting the role. OIDC: groups-claim values, exact. GitHub: `org` or `org/team-slug`, case-insensitive. |
| `roles.<role>.users` | none | Users granting the role. OIDC: `sub`, or an email the provider marks verified. GitHub: `id:<numeric user ID>`; logins are rejected because they can be re-registered. |
| `oidc.issuer_url` | required | Its `/.well-known/openid-configuration` must be reachable. `https`, or `http` on loopback. |
| `oidc.client_id` | required | No whitespace. |
| `oidc.client_secret_env` / `oidc.client_secret_file` | exactly one | See [Secrets](#secrets). |
| `oidc.scopes` | `[openid, profile, email, groups]` | Must include `openid`; no duplicates. |
| `oidc.groups_claim` | `groups` | Read from the ID token, else UserInfo. |
| `oidc.username_claim` | `preferred_username` | Display name only (falls back to `sub`); the actor ID is always `oidc:<sub>`. |
| `github.client_id` | required | GitHub OAuth App client ID, or the GitHub App's. |
| `github.client_secret_env` / `github.client_secret_file` | exactly one | See [Secrets](#secrets). |

Each role needs at least one unique, non-empty group or user. The highest matching role wins. GitHub sign-in derives its OAuth URLs from `github.api_url`, so Enterprise Server needs nothing extra.

```yaml
server:
  public_url: https://deploy.example.com
auth:
  session_ttl: 8h
  oidc:
    issuer_url: https://auth.example.com/application/o/doorstep/
    client_id: doorstep
    client_secret_file: /etc/doorstep/secrets/oidc-client-secret
    scopes: [openid, profile, email]
  roles:
    admin:
      groups: [homelab-admins]
    deployer:
      groups: [developers]
      users: [alice@example.com]
    viewer:
      groups: [family]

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

### `notifications[]`

Named targets that apps reference in `notify`. Contents, payload and delivery: [notifications.md](notifications.md). Try one with [`doorstep notify test`](#doorstep-notify-test).

| Key | Required | Description |
| --- | --- | --- |
| `name` | yes | Unique DNS label (lowercase letters, digits, `-`, at most 63 characters). |
| `type` | yes | `slack` or `webhook`. |
| `webhook_url_env` / `webhook_url_file` | `slack`: exactly one | Slack incoming webhook URL. It is a credential, so there is no inline form. |
| `url` / `url_env` / `url_file` | `webhook`: exactly one | Endpoint. Inline `url` must be `http`/`https` with no user info, query or fragment; use `_env`/`_file` when the URL carries a token. |
| `secret_env` / `secret_file` | `webhook`: at most one | Signs payloads with `X-Doorstep-Signature-256` (HMAC-SHA256 of the body). |
| `events` | no | Subset of `deploy.queued`, `deploy.started`, `deploy.succeeded`, `deploy.failed`, `deploy.rolled_back`, `deploy.cancelled`, `deploy.superseded`, `lock.changed`, `lock.reminder`. Default: all except `deploy.queued`, `deploy.cancelled` and `deploy.superseded`. Empty, unknown or repeated entries are errors. |

Keys of the other type are rejected. `_env` names must be identifiers and `_file` paths absolute ([Secrets](#secrets)).

### `prometheus[]`

Named servers for [`prometheus` gates](#prometheus-gates). Anything serving the Prometheus query API works (Thanos, Mimir, VictoriaMetrics).

```yaml
prometheus:
  - name: main
    url: https://prometheus.monitoring.svc:9091
    bearer_token_file: /var/run/secrets/doorstep/prometheus-token
apps:
  - name: api
    source:
      repo: example-org/api
    image:
      repository: ghcr.io/example-org/api
    gitops:
      repo: example-org/platform
      path: apps/api
    gates:
      after:
        - type: health
        - type: prometheus
          name: error-rate
          query: sum(rate(http_requests_total{app="api",code=~"5.."}[5m])) / sum(rate(http_requests_total{app="api"}[5m]))
          condition: "< 0.05"
```

| Key | Required | Description |
| --- | --- | --- |
| `name` | yes | Unique DNS label; gates reference it as `server`. |
| `url` | yes | `http` or `https` base URL, optional path prefix, no user info, query or fragment. doorstep appends `/api/v1/query` and `/api/v1/query_range`. |
| `bearer_token_env` / `bearer_token_file` | at most one | Bearer token. The file is read per request, so a projected service account token works. |
| `username` | with a password | Basic auth user; no `:` or control characters. |
| `password_env` / `password_file` | with `username`, exactly one | Basic auth password. |
| `allow_http_auth` | no | `true` allows credentials over plain `http` to a non-loopback host. Default `false`. |

Use a bearer token, basic auth or neither. Gates name a server, never a URL, so credentials only reach their own `url`. Redirects are not followed. A server with credentials must use `https` unless loopback; set `allow_http_auth: true` only on a trusted path such as an encrypting service mesh. For a private CA use `SSL_CERT_FILE` or `SSL_CERT_DIR`.

### `apps[]`

One app is one deploy target: one image, one place in a GitOps repository, one Argo CD Application. Model environments as separate apps (`blog-staging`, `blog-prod`).

| Key | Default | Description |
| --- | --- | --- |
| `name` | required | Unique DNS label; used in URLs, commit status contexts and metric labels. |
| `source.repo` | required | GitHub repository that builds the image, `owner/name`. Apps from several owners can share a file. |
| `source.branch` | `main` | Merges to this branch deploy. |
| `source.deployments` | `true` | Report deployments as GitHub deployments on `source.repo` (environment = app name). Set `false` if `on: deployment` workflows should not run. See [notifications.md](notifications.md#github-deployments). |
| `source.statuses` | `true` | Mirror gate results to commit statuses `doorstep/<app>/<phase>/<gate>`. Set `false` where the App lacks commit status write. See [gates.md](gates.md#github-commit-statuses). |
| `source.status_messages` | `false` | Use the gate's message as the status description instead of a fixed one. Descriptions are visible to anyone who can read the repo; enable only if messages cannot leak internal names. |
| `source.required_checks` | all checks | Check runs and commit statuses that must pass before deploy. Unique; must not start with `doorstep/`. See [Required checks](#required-checks). |
| `source.ignore_paths` | none | Extra path patterns, added to the built-in ones, whose changes alone do not deploy. At most 50, unique. See [Commits that change nothing deployable](#commits-that-change-nothing-deployable). |
| `source.default_ignore_paths` | `true` | Set `false` to drop the built-in patterns and ignore only `source.ignore_paths`. |
| `image.repository` | required | Fully qualified, lowercase repository without tag or digest. The host must contain `.` or `:port`, or be `localhost` (no implicit Docker Hub). Images are tagged with the full commit SHA. |
| `gitops.repo` | required | Repository Argo CD syncs from, `owner/name`. |
| `gitops.branch` | `main` | Branch for pin commits or pull requests. |
| `gitops.path` | repository root | App directory; relative, no `..`. |
| `pin` | `kustomize` | How the digest is written; see [Pin strategies](#pin-strategies). |
| `deploy.mode` | `commit` | `commit` pushes to `gitops.branch`; `pull_request` opens a PR that doorstep squash-merges once its required checks pass. See [gitops.md](gitops.md#deploy-modes). |
| `deploy.max_batch` | `10` | Most queued commits collapsed into one deploy, 1 to 100; `1` deploys every commit. See [queue.md](queue.md#batching). |
| `argocd.application` | app name | Application to watch; several apps may share one. |
| `argocd.namespace` | `argocd` | Its namespace. |
| `argocd.sync_timeout` | `10m` | How long a deploy waits for the Application to sync a revision containing the pin and be healthy. With a [`job` gate](#validation-jobs) it must also cover the Job's runtime. See [argocd.md](argocd.md#timeouts). |
| `gates.before` | `checks` | Gates before the pin is written; see [Gates](#gates). |
| `gates.after` | `health` | Gates after Argo CD syncs the pin. |
| `notify` | none | `notifications[]` names; each must exist, once. |
| `migrations` | none | Flag releases with database migrations; see [Migrations](#migrations). |
| `retry` | on, 3 attempts | See [Retries](#retries). |
| `auto_rollback` | `false` | On failed after gates, or a sync that fails after retries, re-pin the last successful unblocked digest and block the failed one. Never crosses a migration release, never rolls back a rollback. See [rollback.md](rollback.md#automatic-rollbacks). |

#### Required checks

Each app is evaluated against its own `required_checks`, so apps sharing a repository can require different checks.

- Names match check run names and commit status contexts exactly (case-sensitive). The reporter is not checked.
- Check runs: `success`, `neutral` and `skipped` pass; any other conclusion fails. A run with a conclusion and `completed_at` counts as finished even if GitHub still says `in_progress`.
- Commit statuses: `success` passes, `pending` is pending, anything else fails.
- `doorstep/*` statuses are doorstep's own [gate mirror](gates.md#github-commit-statuses) and never count.
- The newest run of a name counts. A check run and status with the same name: the worse counts.
- With `required_checks` set, each listed check must report and pass; any failure fails the commit even while others pend.
- With it empty, every reported check must pass, at least one must be reported, and every check suite with runs must complete (covers Actions jobs waiting on `needs:`). A repository without CI never auto-deploys. Listing checks is recommended.
- A failed commit is re-evaluated when checks change and on every poll, so re-running a job can still deploy it.
- Only the head of `source.branch` deploys. A push is ignored if the branch has moved on, so late webhooks never replace newer heads. Tracking a new head supersedes older unqueued commits; if the head is red nothing deploys until a green commit follows or someone deploys manually. Force-pushing back makes the old commit the head again.
- Commits stop being evaluated when the app is removed or its `source.repo`/`source.branch` changes.
- No timeout while waiting for checks; the `checks` gate's `timeout` applies once a deployment exists.

**Security:** anyone who can write check runs or statuses on the repository can satisfy a required check by posting a passing result under its name before the real check runs (once the real check reports, the worse result counts). Grant `statuses: write` and `checks: write` only to integrations you trust to gate production.

#### Commits that change nothing deployable

A green commit whose changes since the target's current deployment are all documentation or repository metadata is recorded as skipped instead of queued. The comparison runs from the commit of the target's newest succeeded deployment, through GitHub's compare API. The commit is skipped only when the head is strictly ahead of that commit and every changed file, including the old name of a renamed file, matches a pattern. Anything else deploys as before: no earlier deployment, a head that is behind or has diverged, an empty diff, more than 300 changed files, or any GitHub error. A blocked commit stays blocked. Skipped commits are never re-evaluated, and their changes ship with the next deploy. Manual deploys are not affected.

The built-in patterns are `**/*.md`, `**/*.markdown`, `docs/**`, `LICENSE`, `LICENSE.*`, `NOTICE`, `CODEOWNERS`, `.github/CODEOWNERS`, `.github/ISSUE_TEMPLATE/**`, `.github/PULL_REQUEST_TEMPLATE*`, `.gitignore`, `.gitattributes` and `.editorconfig`. They never cover `.github/workflows/**` or `.dockerignore`, which can change the image.

```yaml
apps:
  - name: blog
    source:
      repo: example-user/blog
      ignore_paths: [examples/**, "**/*.txt"]
    image:
      repository: ghcr.io/example-user/blog
    gitops:
      repo: example-user/homelab
      path: apps/blog
```

Patterns are relative to the repository root and matched case-sensitively against whole paths with [`path.Match`](https://pkg.go.dev/path#Match) rules per segment; a `**` segment matches any number of directories, including none. `LICENSE` matches only the root file, `**/LICENSE` matches it anywhere. Malformed patterns, leading or trailing slashes, `.` or `..` segments and `**` inside a segment are rejected when the configuration loads. Skips are logged as `commit changes nothing deployable; not enqueued` and counted by `doorstep_intake_commits_skipped_total`. See [ADR 0024](decisions/0024-skip-commits-that-change-nothing-deployable.md).

#### Migrations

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
    migrations:
      labels: [db-migration]
      trailer: true
```

| Key | Default | Description |
| --- | --- | --- |
| `migrations.labels` | none | PR labels marking a migration, case-insensitive. At most 10, each at most 50 characters, unique, no control characters or surrounding whitespace. Count only on a merged PR whose base is `source.branch`. |
| `migrations.trailer` | `true` | Also flag a commit with a `Doorstep-Migration: true` (or `yes`) line. |

Needs at least one label or the trailer. Without the block nothing is detected and no extra GitHub calls are made. A release is flagged when any commit since the previous enqueued deploy matches, or an earlier flagged deploy has not reached the cluster. The flag requires `--confirm-migration-rollback` to roll back across it, withholds automatic rollback across it, and triggers `backup` gates. Labels need **Pull requests: read** ([github-app.md](github-app.md#permissions)). If GitHub cannot be read, the release is not queued until it can (`doorstep_migration_detection_failures_total`). See [rollback.md](rollback.md#migration-aware-releases).

#### Retries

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
    retry:
      enabled: true
      max_attempts: 3
      backoff: 1m
      max_backoff: 10m
```

| Key | Default | Description |
| --- | --- | --- |
| `retry.enabled` | `true` | `false` fails at the first failed attempt (the failure is still classified). |
| `retry.max_attempts` | `3` | Attempts including the first, 1 to 10. Each waits up to `argocd.sync_timeout`. |
| `retry.backoff` | `1m` | Pause before the second attempt, doubling after; 0 to 1 hour. The engine slot is released while paused. |
| `retry.max_backoff` | `10m`, or `backoff` if longer | Cap, from `backoff` to 6 hours. |

Only a deploy or rollback that does not become synced and healthy is retried, and only when the failure is transient or unattributable; version failures, other steps and failed after gates fail at once. With the defaults and a 10 minute sync timeout, a deploy that never becomes healthy fails after 33 minutes. Classification: [engine.md](engine.md#retry-before-rollback).

#### Pin strategies

`pin` holds exactly one of `kustomize` or `yaml`; the default is `kustomize` with `image` = `image.repository`.

| Key | Default | Description |
| --- | --- | --- |
| `pin.kustomize.image` | `image.repository` | `name` of the `images` entry in the kustomization in `gitops.path` (`kustomization.yaml`, `kustomization.yml` or `Kustomization`). doorstep sets its `digest`. |
| `pin.yaml.file` | required | `.yaml`/`.yml` file relative to `gitops.path`, no `..`. |
| `pin.yaml.path` | required | Dot-separated keys; an all-digit segment indexes a sequence (`spec.template.spec.containers.0.image`). Keys containing `.` cannot be addressed. |
| `pin.yaml.format` | `digest` | `digest` writes `sha256:...` (Helm values); `reference` writes `repository@sha256:...` (an `image:` field). |

The target must already exist: the `images` entry (doorstep adds `digest` if missing and leaves `newName`/`newTag`), or a string at the YAML path (`digest: ""` is enough). Only that value changes; the rest of the file is kept byte for byte. Edits, trailers and refused YAML forms: [gitops.md](gitops.md).

#### Gates

`gates.before` and `gates.after` are lists. Omitted lists use the default; `[]` runs none. Each gate's `name` defaults to its type and must be unique per app. Verdicts and evidence: [gates.md](gates.md#built-in-gates).

| `type` | Phase | Settings | Passes when |
| --- | --- | --- | --- |
| `checks` | `before` | `timeout` `30m` | Required checks succeeded. |
| `lock` | `before` | none | No [freeze](locks.md) covers the app. |
| `schedule` | `before` | `windows` (required), `timezone` `UTC`, `apply_to_rollbacks` `false` | Within the [deploy windows](#deploy-windows). |
| `health` | `after` | `timeout` `10m` | Application synced and healthy, not degraded for a minute or more. |
| `soak` | `after` | `duration` (required), `timeout` `duration` + `10m` | Stays synced and healthy for `duration`; `Degraded` restarts the clock. |
| `prometheus` | `after` | see [Prometheus gates](#prometheus-gates) | Query meets its condition/baseline for `success_threshold` samples in a row. |
| `external` | either | `timeout` `24h`, `apply_to_rollbacks` `false`, `reporters` | Another system posted `passed` via the [external gate API](api.md#external-gate-results); see [gates.md](gates.md#external). |
| `backup` | `before` | `webhook` (required), `when` `migration`, `apply_to_rollbacks` `false`, `timeout` `30m` | The backup webhook reports done; see [Backup gate](#backup-gate). |
| `job` | `after` | `job` (required), `timeout` `10m` | The PostSync validation Job succeeded; see [Validation Jobs](#validation-jobs). |

Rollbacks skip `checks`, `lock`, `soak`, `prometheus` and `job`, and skip `schedule`, `external` and `backup` unless `apply_to_rollbacks: true`. `health` always runs.

A `timeout` runs from the gate's first evaluation; a gate still pending then fails the phase ([gates.md](gates.md#timeouts)). `lock` and `schedule` have none: the deployment waits at the head of its queue. A `soak` timeout must exceed `duration`; a `prometheus` timeout must exceed `initial_delay` + (`success_threshold` - 1) × `interval`. Raise an `external` timeout for slow approvals (`timeout: 168h`); keep it short in `gates.after`, where the deployment is already live.

`reporters` restricts who may post an `external` result: `token:<name>` ([API token](authentication.md#api-tokens)) or `user:<provider>:<subject>`. When set, everyone else gets `403`, admins included; when omitted, any caller with `reporter` or higher may. Set it on every production gate so one repository's leaked CI token cannot pass every app's gates.

A gate type in the wrong phase, or a setting that does not belong to the type (even zero or empty), is an error. Timeouts and durations must be positive; omit `timeout` for the default rather than writing `0s`.

#### Prometheus gates

Samples a PromQL query after the deploy; the [`prometheus[]`](#prometheus) section has an example. Verdicts, baseline and evidence: [gates.md](gates.md#prometheus).

| Key | Default | Description |
| --- | --- | --- |
| `server` | the only server | A [`prometheus[]`](#prometheus) name; required with more than one. |
| `query` | required | Returns a scalar or one series (aggregate with `sum`, `max` or `min`). At most 4096 bytes. Checked only by Prometheus: `bad_data` fails the gate at once. |
| `condition` | none | Operator (`<`, `<=`, `>`, `>=`, `==`, `!=`) and number, such as `"< 0.05"`. Always quote it. |
| `interval` | `1m` | Between samples, `10s` to `1h`. |
| `initial_delay` | `0s` | Before the first sample, up to `24h`. |
| `success_threshold` | `5` | Consecutive passing samples to pass, 1 to 1000. |
| `failure_threshold` | `3` | Consecutive failing samples to fail, 1 to 100. |
| `no_data` | `pending` | Empty or NaN: `pending` (neither) or `fail`. |
| `baseline.direction` | `increase` | `increase` when higher is worse, `decrease` when lower is worse. |
| `baseline.ratio` | `0` | Allowed relative change (`0.2` = 20%), at least 0. |
| `baseline.absolute` | `0` | Allowed change in query units, added to the ratio. One of `ratio`/`absolute` must be above 0. |
| `baseline.window` | `30m` | Pre-deploy averaging window; at least `interval`, at most 1000 intervals. |
| `baseline.no_data` | `ignore` | Empty baseline: `ignore` (use `condition` only) or `fail`. |
| `timeout` | `initial_delay` + `success_threshold` × `interval` + `10m` | See [Timeouts](gates.md#timeouts). |

Set `condition`, `baseline` or both (a sample must then satisfy both). With `increase` a sample passes at most *baseline* + \|*baseline*\| × `ratio` + `absolute`; with `decrease` at least *baseline* - \|*baseline*\| × `ratio` - `absolute`. For error rates, `or vector(0)` turns "no errors" into 0 instead of no data.

#### Validation Jobs

A `job` gate passes when a Job running your smoke or API tests succeeds after the deploy. doorstep does not create it: declare it in the GitOps manifests as an Argo CD PostSync hook with a fixed name. Manifest and verdicts: [gates.md](gates.md#job).

```yaml
apps:
  - name: web
    source:
      repo: example-org/web
    image:
      repository: ghcr.io/example-org/web
    gitops:
      repo: example-org/platform
      path: apps/web
    argocd:
      application: web-prod
      sync_timeout: 20m
    gates:
      after:
        - type: health
        - type: job
          name: smoke
          job:
            namespace: web-prod
            name: web-smoke-test
            logs_url: https://argocd.example.com/applications/{argocd_namespace}/{argocd_application}?node=batch%2FJob%2F{namespace}%2F{job}%2F0&tab=logs
```

| Key | Default | Description |
| --- | --- | --- |
| `job.namespace` | required | The Job's namespace, usually the Application's destination (not `argocd.namespace`). |
| `job.name` | required | Fixed `metadata.name`, at most 63 characters (it becomes the pods' `job-name` label). |
| `job.logs_url` | none | Recommended link to the logs, stored in evidence. Placeholders `{app}`, `{namespace}`, `{job}`, `{uid}`, `{deployment}`, `{argocd_namespace}`, `{argocd_application}` are escaped for their position; no link while one is unknown. Absolute `http`/`https`, no credentials; write literal braces as `%7B`/`%7D`. |

The hook must use the default `BeforeHookCreation` delete policy and must not be deleted (`HookSucceeded`, short `ttlSecondsAfterFinished`) before doorstep reads it. Argo CD keeps the sync running while the hook runs, so `argocd.sync_timeout` must cover rollout plus Job; the gate `timeout` covers only a Job that is missing, being replaced or still running after that. doorstep needs `get` on Jobs in `job.namespace` ([install.md](install.md#validation-jobs)).

#### Backup gate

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
    migrations:
      labels: [db-migration]
    gates:
      before:
        - type: checks
        - type: backup
          when: migration
          apply_to_rollbacks: true
          webhook:
            url_env: BLOG_BACKUP_URL
            secret_file: /etc/doorstep/secrets/blog-backup-secret
```

| Key | Default | Description |
| --- | --- | --- |
| `when` | `migration` | `migration`: only deployments flagged with migrations; `always`: every deploy. |
| `apply_to_rollbacks` | `false` | Also run for rollbacks (`when` then uses the rollback's own flag, set by a confirmed rollback across migrations). |
| `timeout` | `30m` | From the first request; a backup still running then fails the deploy. |
| `webhook.url`, `webhook.url_env`, `webhook.url_file` | exactly one | Endpoint. Literal `url`: absolute `http`/`https`, no user info, query or fragment. |
| `webhook.secret_env`, `webhook.secret_file` | exactly one | Signs requests with `X-Doorstep-Signature-256`. Required, since the endpoint starts a backup. |

The gate runs after every other `before` gate has passed or been skipped, wherever it is listed. Request and response protocol: [gates.md](gates.md#backup).

#### Deploy windows

A `schedule` gate holds deploys outside allowed periods or inside denied ones. Each `windows` entry:

| Key | Default | Meaning |
| --- | --- | --- |
| `effect` | required | `allow` or `deny`. |
| `cron` | required | Five-field cron for when the window opens (`0 17 * * 5` = Fridays 17:00). Ranges, lists, steps and names allowed; no seconds, `@daily`/`@every`, or `TZ=` prefixes. |
| `duration` | required | How long it stays open, positive, at most 366 days. |
| `timezone` | gate's `timezone` | IANA zone, such as `Europe/London`. |
| `name` | none | Shown in messages; at most 100 characters. |

The gate `timezone` defaults to `UTC`; `Local` is rejected. Zone data is built in. At most 100 windows per gate.

Any active `deny` holds the deploy. Otherwise, if any `allow` windows exist, one must be active. A held deployment waits at the head of its queue. A deploy already past its before gates is not stopped when a window closes.

Business hours on weekdays, a Christmas freeze, shared with a YAML anchor:

```yaml
apps:
  - name: shop
    source:
      repo: example-org/shop
    image:
      repository: ghcr.io/example-org/shop
    gitops:
      repo: example-org/platform
      path: apps/shop
    gates:
      before:
        - type: checks
        - type: schedule
          timezone: Europe/London
          windows: &office-hours
            - effect: allow
              name: business hours
              cron: "0 9 * * 1-5"
              duration: 8h
            - effect: deny
              name: christmas
              cron: "0 0 24 12 *"
              duration: 72h
  - name: checkout
    source:
      repo: example-org/checkout
    image:
      repository: ghcr.io/example-org/checkout
    gitops:
      repo: example-org/platform
      path: apps/checkout
    gates:
      before:
        - type: checks
        - type: schedule
          name: office-hours
          timezone: Europe/London
          apply_to_rollbacks: true
          windows: *office-hours
```

A weekend freeze: `{effect: deny, cron: "0 17 * * 5", duration: 63h}`. `duration` is elapsed time, and firings in the hour skipped or repeated by a daylight saving change fire zero or two times; keep firings outside 01:00-03:00 local or use `UTC` ([gates.md](gates.md#schedule)).

#### Rules across apps

- App and notification names are unique.
- Two apps must not write the same pin (same GitOps repository, case-insensitive, branch, file, and kustomize image name or YAML path).
- A `yaml` pin must not target a kustomization that another app's `kustomize` pin writes.
- Apps may share source repositories, GitOps repositories and Argo CD Applications.

### Full example

Two owners, both pin strategies and deploy modes, freeze, soak, Prometheus, Job and backup gates, migrations, retries with pod diagnostics, and both notification types:

```yaml
server:
  shutdown_delay: 10s
  metrics_listen_addr: :9090
  public_url: https://doorstep.example.com
log:
  format: json
database:
  url_file: /etc/doorstep/secrets/database-url
github:
  app_id: "123456"
  private_key_file: /etc/doorstep/secrets/github-app-private-key.pem
  webhook_secret_file: /etc/doorstep/secrets/github-webhook-secret
registry:
  credentials_file: /etc/doorstep/registry/.dockerconfigjson
locks:
  reminder_interval: 12h
intake:
  poll_interval: 2m
engine:
  concurrency: 8
kubernetes:
  pod_diagnostics: true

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
    image:
      repository: ghcr.io/example-user/blog
    gitops:
      repo: example-user/homelab
      path: apps/blog
    notify: [ops]

  - name: api-staging
    source:
      repo: example-org/api
      required_checks: [test, lint]
    image:
      repository: ghcr.io/example-org/api
    gitops:
      repo: example-org/platform
      path: envs/staging/api
    pin:
      kustomize:
        image: api
    gates:
      after:
        - type: health
          timeout: 5m
        - type: external
          name: e2e
          timeout: 30m
          reporters: [token:ci-api-e2e]
    notify: [ops, hooks]

  - name: api-prod
    source:
      repo: example-org/api
      branch: release
      required_checks: [test, lint, e2e]
      deployments: false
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
      max_batch: 5
    migrations:
      labels: [db-migration]
    argocd:
      application: api
      namespace: argo-cd
      sync_timeout: 20m
    retry:
      max_attempts: 2
      backoff: 2m
    auto_rollback: true
    gates:
      before:
        - type: checks
          timeout: 1h
        - type: lock
        - type: schedule
          name: weekend-freeze
          windows:
            - effect: deny
              cron: "0 17 * * 5"
              duration: 63h
        - type: backup
          timeout: 45m
          webhook:
            url_file: /etc/doorstep/secrets/api-backup-url
            secret_env: DOORSTEP_API_BACKUP_SECRET
      after:
        - type: health
        - type: soak
          duration: 30m
        - type: prometheus
          name: error-rate
          query: (sum(rate(http_requests_total{app="api",code=~"5.."}[5m])) or vector(0)) / sum(rate(http_requests_total{app="api"}[5m]))
          condition: "< 0.05"
          initial_delay: 2m
          baseline:
            ratio: 0.2
            absolute: 0.001
        - type: job
          name: smoke
          job:
            namespace: api
            name: api-smoke-test
            logs_url: https://argocd.example.com/applications/{argocd_namespace}/{argocd_application}?node=batch%2FJob%2F{namespace}%2F{job}%2F0&tab=logs
    notify: [ops, hooks]
```

On Kubernetes, keep the file in a ConfigMap mounted at `DOORSTEP_CONFIG` and secrets in a mounted Secret; the [kustomize base](install.md#configuration) does this.

## `doorstep token`

```sh
doorstep token create --name NAME --role viewer|deployer|admin [--expires-in DURATION]
doorstep token list
doorstep token revoke NAME
```

Manages API tokens directly in the database. `create` prints the token once on stdout and details on stderr. Takes the same settings as [`doorstep migrate`](#doorstep-migrate) and refuses to run on a schema that is behind (run `doorstep migrate`). `--actor NAME` (or `DOORSTEP_ACTOR`) is audited as `cli:NAME`; the default is `cli:<OS user>`. See [authentication.md](authentication.md#api-tokens).

## `doorstep session`

```sh
doorstep session list
doorstep session revoke --user USER
doorstep session revoke --all
```

Lists and immediately ends sign-in sessions, directly in the database. `--user` matches username (case-insensitive), subject or actor ID (`github:583231`). Each revoke writes a `session.revoke` audit row. Same flags as `doorstep token`, including `--actor`. See [authentication.md](authentication.md#ending-sessions).

## `doorstep config validate`

```sh
doorstep config validate --config config.yaml
```

Validates the file with `serve`'s rules, without a server, for the GitOps repository's CI. It does not read secrets, apply `DOORSTEP_*` overrides or flags, or require a database URL, so `serve` can still reject the environment (and a file with a sign-in provider must set `server.public_url` itself). Needs `--config` or `DOORSTEP_CONFIG`. Prints `ok: N apps, M notification targets` and exits 0, or every error and exits 1.

## `doorstep argocd status`

```sh
doorstep argocd status <app> --config config.yaml [--kubeconfig PATH] [--kube-context NAME] [--revision SHA]
```

Reads the app's Application with `serve`'s Kubernetes connection and prints sync state, revision, last operation, health and unhealthy resources. `--revision` also reports whether the synced revision contains that GitOps commit and whether the app counts as ready. Exits 1 if the Application cannot be read: a quick RBAC check. See [argocd.md](argocd.md#doorstep-argocd-status).

## `doorstep notify test`

```sh
doorstep notify test <notification-name> --config config.yaml
```

Sends one synthetic `deploy.succeeded` to the named target (even if its `events` exclude it), one attempt, with `serve`'s secrets, `DOORSTEP_PUBLIC_URL` and HTTP client. Prints `ok: sent deploy.succeeded to <name> (<type>)`, or the reason without the URL (`unexpected response 404 Not Found: no_service`) and exits 1. See [notifications.md](notifications.md#testing-a-target).

## Secrets

Secrets are never inline in the configuration file.

Notification secrets, Prometheus credentials (`prometheus[].bearer_token_*`, `prometheus[].password_*`), backup webhook URLs and secrets (`webhook.url_*`, `webhook.secret_*`) and sign-in client secrets (`auth.oidc.client_secret_*`, `auth.github.client_secret_*`) use a pair: `*_env` names an environment variable, `*_file` an absolute path (such as a mounted Secret). Set at most one, exactly one where required. One trailing newline is removed; empty is an error; files are capped at 64 KiB.

`serve` reads all of them at startup and refuses to start if any is unset, unreadable, too large or empty, reporting all together; errors name the setting, never the value. They are re-read on each use, so rotation needs no restart. `config validate` only checks the references are well formed.

The database URL, GitHub App key, webhook secret and registry credentials are referenced only by path in the file (`database.url_file`, `github.private_key_file`, `github.webhook_secret_file`, `registry.credentials_file`) or passed by the variables in [Database](#database) and [GitHub App](#github-app). The key and webhook secret are read once at startup; rotating them needs a restart.
