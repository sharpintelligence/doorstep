# Notifications

doorstep reports to Slack, signed webhooks and GitHub deployments. Targets are defined in [`notifications[]`](configuration.md#notifications) and attached with `apps[].notify`; `doorstep notify test <name>` sends a test message. Notifications are best effort: a failed one never affects a deploy, and a crash can lose one.

## Events

| Event | When | Default |
| --- | --- | --- |
| `deploy.queued` | queued | no |
| `deploy.started` | started | yes |
| `deploy.retrying` | first retry on the same version, with the diagnosis | yes |
| `deploy.succeeded` | passed its gates | yes |
| `deploy.failed` | failed, with the retry decision and any automatic rollback | yes |
| `deploy.rolled_back` | a rollback succeeded | yes |
| `deploy.cancelled`, `deploy.superseded` | cancelled, or replaced by a newer deploy | no |
| `deploy.skipped` | not deployed because the commit changes nothing deployable, with the reason | no |
| `lock.changed`, `lock.reminder` | a freeze was taken, released or expired; still held | yes |

Set `server.public_url` so messages link to the deployment. Releases before `deploy.skipped` existed reject it in `events`, so enabling it rules out rolling doorstep back to one of them without removing it first.

## Slack

An [incoming webhook](https://api.slack.com/messaging/webhooks) URL (Mattermost works too). Messages are coloured by outcome and show commit, digest, requester and failure reason; text is escaped so commit messages cannot mention `@channel`.

## Webhooks

A `POST` with headers `X-Doorstep-Event`, `X-Doorstep-Delivery` (the same on retries) and, with a secret, `X-Doorstep-Signature-256: sha256=<hex HMAC-SHA256 of the body>`:

```json
{
  "version": 1,
  "id": "4f1c2a9e8b7d6c5e4f3a2b1c0d9e8f7a",
  "type": "deploy.failed",
  "occurred_at": "2026-11-23T10:30:00Z",
  "app": "blog",
  "environment": "default",
  "actor": "token:ops",
  "deployment": {
    "id": 42, "kind": "deploy", "state": "failed", "source": "api", "requested_by": "token:ops",
    "commit": {"repository": "example-user/blog", "sha": "0123456789abcdef0123456789abcdef01234567"},
    "image": "ghcr.io/example-user/blog:0123456789abcdef0123456789abcdef01234567",
    "digest": "sha256:9b2c...", "previous_digest": "sha256:1a3c...",
    "failure_reason": "health gate: Application blog is Degraded",
    "url": "https://doorstep.example.com/deployments/42"
  }
}
```

Lock events carry `lock` (`owner`, `reason`, `change`, `expires_at`) instead of `deployment`. New fields may appear within version 1. Verify the signature over the raw body before parsing; the scheme matches GitHub's, so tools that verify GitHub webhooks verify these. Answer `2xx`. Each delivery gets up to 4 attempts; `4xx` other than `408` and `429` are not retried.

```python
import hashlib, hmac

def verify(secret: bytes, body: bytes, header: str) -> bool:
    expected = "sha256=" + hmac.new(secret, body, hashlib.sha256).hexdigest()
    return hmac.compare_digest(expected, header)
```

## GitHub deployments

Each deployment is mirrored as a GitHub deployment on the app's repository, with environment = app name, so commits and the *Environments* page show what runs where. Statuses are `queued`, `in_progress`, `success`, `failure` or `inactive`; failure reasons are never posted. A deploy skipped after it was queued ends `inactive` with `Skipped: no code changes`; a commit skipped before it was queued gets no GitHub deployment. It needs *Deployments* write; set `source.deployments: false` if `on: deployment` workflows should not run.
