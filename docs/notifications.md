# Notifications

doorstep reports what it does through:

- **Slack** incoming webhooks (or a Slack-compatible receiver such as Mattermost);
- **generic webhooks**: signed, versioned JSON;
- **GitHub deployments** on the application repository, so commits, pull requests and the *Environments* page show what runs where.

Slack and webhook targets are configured in `notifications[]` and attached with `apps[].notify` ([configuration.md](configuration.md#notifications)). GitHub deployments are reported for every app whenever the GitHub App is configured, unless the app opts out. Gate results are mirrored separately to GitHub commit statuses ([gates.md](gates.md#github-commit-statuses)).

Notifications are best effort: a failed or slow one never delays, fails or rolls back a deploy. The deployment history is the record ([ADR 0006](decisions/0006-notifications-are-best-effort.md)).

## Events

| Event | When | Default |
| --- | --- | --- |
| `deploy.queued` | a deployment was queued | no |
| `deploy.started` | a deployment or rollback started | yes |
| `deploy.retrying` | the first attempt did not become healthy and doorstep is [retrying the same version](engine.md#retry-before-rollback); sent once per deployment, with the diagnosis and plan | yes |
| `deploy.succeeded` | passed its gates (after a retry: `succeeded on attempt 2 of 3`) | yes |
| `deploy.failed` | failed; a failed rollback is shown more prominently. The message carries the retry decision and, with `auto_rollback`, what the [automatic rollback](engine.md#automatic-rollback) did or why it was withheld | yes |
| `deploy.rolled_back` | a rollback succeeded | yes |
| `deploy.cancelled` | cancelled | no |
| `deploy.superseded` | a queued deployment was replaced by a newer one | no |
| `lock.changed` | a freeze lock was acquired, released or expired | yes |
| `lock.reminder` | a freeze lock is still held | yes |

Choose a target's events with `events`; omitted means the defaults above. An empty list, unknown or repeated event is a configuration error.

```yaml
notifications:
  - name: alerts
    type: slack
    webhook_url_file: /etc/doorstep/secrets/slack-alerts-url
    events: [deploy.failed, deploy.rolled_back]
```

A failing deploy with `auto_rollback: true` produces: `deploy.failed` (saying the rollback was queued, or why not), `deploy.queued` for the rollback (plus `deploy.cancelled` for queued deploys of the blocked commit), `deploy.started`, then `deploy.rolled_back` or a rollback `deploy.failed`, which needs a person.

An app freeze goes to that app's targets. A global freeze goes once per app, marked `global freeze`, skipping apps whose targets already received it, so a shared channel gets one message.

## Links

Set `server.public_url` (`--public-url`, `DOORSTEP_PUBLIC_URL`) so messages link to `<public_url>/deployments/<id>`, the webhook payload carries `url`, and GitHub deployment statuses get a `log_url`. Without it these links are omitted. Commit links use the GitHub web host derived from `github.api_url`.

## Slack

Create an [incoming webhook](https://api.slack.com/messaging/webhooks) and provide its URL through `webhook_url_env` or `webhook_url_file`. The URL is a credential: it is re-read for every message (rotation needs no restart), never logged, and stripped from errors. Any `http(s)` host is accepted.

Each message has a plain `text` line (`blog: deploy #42 succeeded`) and an attachment coloured by outcome: blue queued/started, green succeeded, amber rolled back, red failed, dark red failed rollback, purple lock acquired/reminder, grey cancelled/superseded/lock released. Fields show the commit, short digest, requester, duration and failure reason (cut to 500 characters); lock messages show owner, reason, held time and expiry. All text is escaped, so a commit message cannot `@channel` or inject links.

## Generic webhooks

`POST` with `Content-Type: application/json` and:

| Header | Value |
| --- | --- |
| `User-Agent` | `doorstep/<version>` |
| `X-Doorstep-Event` | the event, such as `deploy.succeeded` |
| `X-Doorstep-Delivery` | random 128-bit hex ID, the same on every retry |
| `X-Doorstep-Signature-256` | `sha256=` + hex HMAC-SHA256 of the raw body; only when `secret_env` or `secret_file` is set |

Body (version 1):

```json
{
  "version": 1,
  "id": "4f1c2a9e8b7d6c5e4f3a2b1c0d9e8f7a",
  "type": "deploy.failed",
  "occurred_at": "2026-11-23T10:30:00Z",
  "app": "blog",
  "environment": "prod",
  "actor": "token:ops",
  "message": "optional free text",
  "deployment": {
    "id": 42,
    "kind": "deploy",
    "state": "failed",
    "source": "api",
    "requested_by": "token:ops",
    "commit": {"repository": "example-user/blog", "sha": "0123456789abcdef0123456789abcdef01234567"},
    "image": "ghcr.io/example-user/blog:0123456789abcdef0123456789abcdef01234567",
    "digest": "sha256:9b2c...",
    "previous_digest": "sha256:1a3c...",
    "pin_commit_sha": "89abcdef0123456789abcdef0123456789abcdef",
    "failure_reason": "health gate: Application blog is Degraded",
    "rollback_of_id": 41,
    "started_at": "2026-11-23T10:28:25Z",
    "finished_at": "2026-11-23T10:30:00Z",
    "url": "https://doorstep.example.com/deployments/42"
  },
  "lock": {
    "kind": "freeze",
    "owner": "user:oidc:3f2a",
    "reason": "database migration",
    "change": "acquired",
    "created_at": "2026-11-23T07:30:00Z",
    "expires_at": "2026-11-23T14:30:00Z"
  }
}
```

`deployment` is present for `deploy.*`, `lock` for `lock.*`. Empty optional fields are omitted. New fields may appear within version 1; a breaking change bumps `version`. Examples of every event: `internal/notify/testdata/webhook`.

### Verifying a delivery

HMAC the exact received bytes before parsing and compare in constant time. Use `id` to drop duplicates and `occurred_at` to reject old deliveries; both are signed. The scheme matches GitHub's `X-Hub-Signature-256`, so tools such as [adnanh/webhook](https://github.com/adnanh/webhook) and n8n verify it without code.

```python
import hashlib, hmac

def verify(secret: bytes, body: bytes, header: str) -> bool:
    expected = "sha256=" + hmac.new(secret, body, hashlib.sha256).hexdigest()
    return hmac.compare_digest(expected, header)
```

Answer with any `2xx`. doorstep reads at most 4 KiB of the response.

## Delivery

- **Non-blocking.** The engine hands a notification to the dispatcher, which queues it per target without network I/O.
- **Per-target queues** of 64 with one worker each, so a slow target delays no other and each receives events in order. A full queue drops the notification and counts it.
- **Retries.** Up to 4 attempts of 10 s each, backoff about 1, 2, 4 s (±20%), `Retry-After` honoured up to 30 s. Retried: network errors, timeouts, `408`, `429`, `5xx`, GitHub rate limits and unreadable secrets. Not retried: other `4xx` and `3xx`. Redirects are never followed.
- **Shutdown.** Queued notifications are delivered until `server.shutdown_timeout`; the rest are dropped and counted.
- **Not durable, at most once.** Queues are in memory and events are sent after the transition commits, with no outbox. A crash can lose events; none is sent twice. With several replicas, each sends the events of the deployments it works on. `deploy.queued` is sent after the enqueue commits, so it can arrive after `deploy.started`.
- **Observability.** Failures are logged at `warn` with target, event, app, deployment and error, never the URL or secret. `doorstep_notifications_total{type,result}` counts `sent`, `failed` and `dropped` ([metrics.md](metrics.md)).

## GitHub deployments

With the GitHub App configured, each deployment is mirrored as a [GitHub deployment](https://docs.github.com/en/rest/deployments/deployments) on `source.repo`. This needs **Deployments: Read and write** ([github-app.md](github-app.md#permissions)).

| doorstep event | GitHub status |
| --- | --- |
| `deploy.queued` | `queued` |
| `deploy.started` | `in_progress` |
| `deploy.succeeded`, `deploy.rolled_back` | `success` |
| `deploy.failed` | `failure` |
| `deploy.cancelled`, `deploy.superseded` | `inactive` |

`deploy.retrying` and lock events are not reported.

- **Environment** is the app name. Model environments as separate apps (`blog-staging`, `blog-prod`).
- **One GitHub deployment per doorstep deployment**, on the full commit SHA, task `deploy`, `auto_merge` off, no required contexts. Payload: `{"doorstep_deployment_id": 42, "kind": "deploy"}`, plus `rollback_of_id` for rollbacks.
- Statuses use `auto_inactive`, so a success marks the previous deployment inactive, and carry `log_url` when `server.public_url` is set.
- **Rollbacks** get their own GitHub deployment on the commit they re-pin, so the environment shows what is actually running.
- **Descriptions** are short and fixed (`Deploying`, `Failed`, `Rollback failed`, `Superseded by #44`). Failure reasons are never posted, because anyone who can read the repository sees them.
- doorstep stores no GitHub deployment IDs; it finds them by commit, environment and payload, so any replica or restart finds the same one.
- Deployments without a valid commit SHA or `owner/name` repository are skipped.

To opt an app out (for example when `on: deployment` workflows should not run), set `apps[].source.deployments: false`.

A `403` or `404` that is not a rate limit means the App lacks the permission or is not installed. It is not retried; doorstep logs `cannot report deployments to github` once per repository per hour and keeps deploying. Rate limits (`429`, or a `403` with `x-ratelimit-remaining: 0`, `Retry-After` or a secondary-limit message) are retried, waiting up to 30 s.

On GitHub's side: `on: deployment` and `on: deployment_status` workflows run for these events, and environment protection rules do not apply to API-created deployments, so they do not hold doorstep back.

## Testing a target

```sh
doorstep notify test <notification-name> --config /etc/doorstep/config.yaml
```

Sends one synthetic `deploy.succeeded` to the target (even if its `events` exclude it) with one attempt and the server's secrets, links and HTTP client. The message says nothing was deployed and has no deployment link. Prints `ok: sent deploy.succeeded to <name> (<type>)`, or the error (without the URL) and exits 1. It reads the same environment variables as `serve`.
