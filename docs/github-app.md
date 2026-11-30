# GitHub App

doorstep talks to GitHub only as a [GitHub App](https://docs.github.com/en/apps/creating-github-apps/about-creating-github-apps/about-creating-github-apps), with no personal access tokens, deploy keys or SSH keys. One App serves every repository, across any number of accounts. It is used to:

- commit digest pins to the GitOps repository, or open pull requests for them;
- read check runs and statuses to decide whether a commit is green;
- write commit statuses mirroring doorstep's gates;
- create GitHub deployments ([notifications.md](notifications.md#github-deployments));
- receive webhooks that start deployments.

## Create the App

Under **Settings → Developer settings → GitHub Apps → New GitHub App** (or the organization's settings):

| Setting | Value |
| --- | --- |
| Homepage URL | your doorstep URL or this repository |
| Webhook | active if GitHub can reach doorstep, URL `https://<doorstep host>/webhooks/github`; inactive for polling only ([Polling](#polling)) |
| Webhook secret | e.g. `openssl rand -hex 32`; always set one when active |
| Where can this GitHub App be installed? | **Any account** to install on several accounts, otherwise *Only on this account* |

### Permissions

| Permission | Access | Needed on | Why |
| --- | --- | --- | --- |
| Metadata | Read | all | mandatory |
| Contents | Read and write | GitOps repository; read on application repositories | commit pins; read branch heads, compare commits for `migrations` |
| Pull requests | Read and write | GitOps repository; read on application repositories with `migrations.labels` | manage pin pull requests in `pull_request` mode; read labels of merged pull requests for [migration releases](rollback.md#migration-aware-releases) |
| Checks | Read | application repositories | CI gate |
| Commit statuses | Read and write | application repositories | CI gate; `doorstep/<app>/<phase>/<gate>` statuses ([gates.md](gates.md#github-commit-statuses)) |
| Deployments | Read and write | application repositories | a GitHub deployment per doorstep deployment |

No organization or account permissions are needed.

**GitHub grants one permission set to every repository in an installation**, so write access to the GitOps repository means write access to every selected repository. Least privilege comes from the selection: install with **Only select repositories** (never *All repositories*), select only the GitOps and application repositories, and review the selection as repositories come and go.

Notes:

- Green-ness is read with up to 1,000 results per request (check runs, statuses, suites); more is an error rather than a partial evaluation. Large monorepos should list `required_checks`, which makes doorstep read only those check runs.
- Missing *Commit statuses* write: `403`, logged as `cannot mirror gates to github` once per repository per hour; deploys continue. Or set `apps[].source.statuses: false`.
- Missing *Deployments* write: same pattern with `cannot report deployments to github`; or set `apps[].source.deployments: false`. Adding a permission to an installed App needs each installation owner to accept it (**Settings → GitHub Apps** or GitHub's email).
- `pull_request` mode: enable **Allow squash merging** on the GitOps repository. doorstep merges its own pull requests once required checks pass, and only if they change nothing but its pin ([gitops.md](gitops.md#pull_request)). If rules require approving reviews, or forbid direct pushes in `commit` mode, add the App to the bypass list.

### Events

Subscribe to **Push**, **Check suite**, **Check run** and **Status**. `installation` events arrive without subscribing; other events are answered `200` and ignored.

## Install the App

From `https://github.com/apps/<slug>`, choose **Install** for each account that owns repositories doorstep manages, with **Only select repositories**. doorstep finds the installation for each repository itself; no configuration is needed.

## Private key

Under **Private keys**, choose **Generate a private key**. doorstep accepts PKCS #1 (GitHub's format) or PKCS #8, RSA of at least 2048 bits. The App ID may be the numeric **App ID** or the **Client ID** (GitHub's recommendation; older GitHub Enterprise Server accepts only the numeric ID). All settings: [configuration.md](configuration.md#github-app).

### Kubernetes

Store the key as `github-app-private-key.pem` in the `doorstep` Secret ([install.md](install.md#secret-keys)) and reference it:

```yaml kubernetes
github:
  app_id: "Iv23liAbCdEf"
  private_key_file: /etc/doorstep/secrets/github-app-private-key.pem
```

### Docker Compose

Pass the key inline with newlines escaped as `\n` (env files cannot hold multi-line values):

```sh
printf 'DOORSTEP_GITHUB_APP_PRIVATE_KEY=%s\n' "$(awk '{printf "%s\\n", $0}' doorstep.2026-01-01.private-key.pem)" >> github.env
```

```yaml
services:
  doorstep:
    env_file: github.env
    environment:
      DOORSTEP_GITHUB_APP_ID: "Iv23liAbCdEf"
```

Keep `github.env` out of version control.

### Startup

With an App ID or key set, `serve` refuses to start if the key is missing, malformed or too small, then logs `github app configured`. It does not call GitHub at startup, and readiness does not depend on GitHub. With no GitHub settings it logs `github app not configured`.

## Webhooks

GitHub posts to `POST /webhooks/github` on the main listener. It is not behind sign-in; every delivery is authenticated by its signature.

1. Generate a secret: `openssl rand -hex 32`.
2. On the App, set the webhook URL and secret, keep SSL verification on, mark it **Active**.
3. Give doorstep the same secret, either as a file (`github.webhook_secret_file` or `DOORSTEP_GITHUB_WEBHOOK_SECRET_FILE`; on Kubernetes the `github-webhook-secret` key, [install.md](install.md#secret-keys)) or inline (`DOORSTEP_GITHUB_WEBHOOK_SECRET`):

```yaml kubernetes
github:
  app_id: "Iv23liAbCdEf"
  private_key_file: /etc/doorstep/secrets/github-app-private-key.pem
  webhook_secret_file: /etc/doorstep/secrets/github-webhook-secret
```

The secret is read once at startup (one trailing newline trimmed); an empty or unreadable secret stops `serve`, and a secret without the App ID and key is a configuration error. Without a secret the route returns `404` and `serve` logs `github webhooks disabled, polling only`. Unsigned payloads are never accepted.

### What a delivery does

| Event | Effect |
| --- | --- |
| `push` to a branch | apps following that repository and branch track the commit if it is still the head. Deletions, tags and other branches are ignored |
| `status` with a `doorstep/` context | ignored: doorstep's own statuses never count as CI ([configuration.md](configuration.md#required-checks)) |
| `check_run`, `check_suite`, `status` | re-evaluate tracked commits for that SHA; a green commit is queued once |
| `installation`, `installation_repositories` | drop this replica's cached installation and token; other replicas recover within an hour or on the next `404`/`403` |
| `ping`, anything else | `200` |

Processing gets up to 25 seconds, but GitHub stops waiting after 10, so a slow delivery shows as timed out in **Recent Deliveries** even though it completed.

| Response | Meaning |
| --- | --- |
| `200 {"status":"processed"}` | handled |
| `200 {"status":"ignored"}` | not something doorstep acts on |
| `200 {"status":"duplicate"}` | this `push` was already handled |
| `400` | missing `X-GitHub-Event`/`X-GitHub-Delivery`, invalid JSON, or no repository or SHA |
| `401` | missing or wrong `X-Hub-Signature-256` |
| `405` | not a `POST` |
| `409` | the same `push` is being handled right now; redeliver later if that attempt failed |
| `413` | body over 5 MiB |
| `500` | handling failed (e.g. GitHub unreadable); not marked handled |

**Redeliveries.** Handled `push` delivery IDs are kept for seven days, so a redelivered success answers `duplicate`; a failed one is processed again from **Advanced → Recent Deliveries**. A delivery interrupted by a doorstep restart can be redelivered after 35 seconds. Check and status deliveries are always reprocessed (harmless). GitHub does not redeliver on its own; the poller catches anything missed.

## Polling

Every replica runs a poller (`intake.poll_interval`, default `1m`, `0` disables). Each cycle, one replica reads the head of every followed branch, treats a new head like a push, and re-checks open commits no webhook evaluated in the last half interval. A green head deploys within about one interval of CI finishing, even with webhooks off. The poller compares against what intake recorded, so a force-push back to an older commit is caught even if its webhook was lost. A cycle is cut off after `max(interval, 1m)`; cycles never overlap.

There is no baseline: a new app, or doorstep after downtime, tracks the current head and deploys it once green, through the normal queue.

The default costs about 60 reads per hour per followed branch plus a few per open commit, well under GitHub's 5,000 per hour per installation. With both webhooks and polling off, `serve` warns that nothing detects new commits.

## GitHub Enterprise Server

Set `DOORSTEP_GITHUB_API_URL` to the REST root, e.g. `https://ghe.example.com/api/v3`. It must be `https` except for loopback hosts.

## How tokens are handled

- Installation lookups are cached per repository for an hour; uncovered or suspended repositories are never cached. On `404` (uninstalled) or `403` (suspended) when minting, cached lookups for that installation are dropped.
- Installation tokens (one hour) are kept in memory per installation and renewed five minutes before expiry; a `401` drops the cached token.
- Tokens, JWTs and keys are never logged or written to disk, and are sent only to the configured API host; requests or redirects elsewhere are refused.

## Rotating the private key

1. Generate a new key on the App (the old one stays valid).
2. Update the Secret or env file and restart doorstep.
3. Once all replicas use the new key, delete the old one.

Tokens minted with the old key last at most an hour, so there is no downtime.

## Rotating the webhook secret

GitHub holds one secret per App, so expect a brief window of `401`s:

1. Update the Secret or environment.
2. Set the new value on the App and restart doorstep at once (it reads the secret only at startup).
3. Redeliver failures, or let the poller catch up.

## Troubleshooting

| Symptom | Cause and fix |
| --- | --- |
| Deliveries fail with `401` | Secrets differ, or doorstep was not restarted after rotation. |
| Deliveries fail with `413` | Payload over 5 MiB (a huge push). The poller picks up the head within one interval. |
| Deliveries get `404` | No webhook secret configured. Set `github.webhook_secret_file` or deactivate the webhook. |
| `github app is not installed for the repository` | Install the App on that account or add the repository to the selection; picked up on the next request. |
| `github app installation is suspended` | Unsuspend it under the account's **Settings → GitHub Apps**. |
| `github api: 401 Unauthorized` with `'Expiration time' claim` or `'Issued at' claim` | Host clock off by more than about a minute. Run NTP. |
| `github api: 401 Unauthorized` with `A JSON web token could not be decoded` or `Integration not found` | App ID and key do not match, or the key was deleted. |
| `invalid github app private key` at startup | Not a PEM RSA key of ≥ 2048 bits, or an inline value lost its newlines. Use a file or escape newlines as `\n`. |
| `cannot report deployments to github` | *Deployments* write missing or not accepted, or repository not selected. Fix, or set `source.deployments: false`. Deploys continue. |
| `cannot mirror gates to github` | *Commit statuses* write missing or not accepted, or repository not selected. Fix, or set `source.statuses: false`. Deploys continue. |
| `reading migration flags failed; not enqueued` | doorstep could not read commits or pull requests for an app with `migrations`, usually *Pull requests* read missing or GitHub down. Retried on the next check event or poll. |
| `request host does not match the github api url` | A request or redirect left `DOORSTEP_GITHUB_API_URL`; check it, especially on GitHub Enterprise Server. |
