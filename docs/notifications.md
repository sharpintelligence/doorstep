# Notifications

doorstep reports to Slack, signed webhooks (including ntfy) and GitHub deployments. Targets are defined in [`notifications[]`](configuration.md#notifications) and attached with `apps[].notify`; `doorstep notify test <name>` sends a test message. Notifications are best effort: a failed one never affects a deploy, and a crash can lose one.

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
| `merge.misplaced` | a [delegated merge](promoted-apps.md#a-merge-into-the-wrong-branch) landed on the wrong branch, or [onto another commit](promoted-apps.md#a-base-branch-that-moves-during-the-merge) than the reviewed one without the approver being told, or could not be confirmed for 15 minutes, and needs a person; sent once to each target of the repository's promoted apps and, for a repository in [`delegated_merge.repositories`](configuration.md#delegated_mergerepositories), of its image apps and the entry's `notify`. Where no app has such a target, `app` in the message is the repository | yes |

Set `server.public_url` so messages link to the deployment. Releases before `deploy.skipped` or `merge.misplaced` existed reject them in `events`, so naming one rules out rolling doorstep back to such a release without removing it first. A target that lists `events` gets `merge.misplaced` only if the list names it.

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
    "id": 42, "number": 7, "kind": "deploy", "state": "failed", "source": "api", "requested_by": "token:ops",
    "commit": {"repository": "example-user/blog", "sha": "0123456789abcdef0123456789abcdef01234567"},
    "image": "ghcr.io/example-user/blog:0123456789abcdef0123456789abcdef01234567",
    "digest": "sha256:9b2c...", "previous_digest": "sha256:1a3c...",
    "failure_reason": "health gate: Application blog is Degraded",
    "url": "https://doorstep.example.com/apps/blog/deployments/7"
  }
}
```

A deployment of several images has `images` (each with `repository`, `digest`, `previous_digest` and `tag`, the commit it was built from) instead of `image`, and its `digest` and `previous_digest` identify the whole set.

`number` is the deployment's number in its app, shown as `#7` in messages; `id` is unique across apps ([api.md](api.md#deployment-numbers)). A rollback also has `rollback_of_id` and `rollback_of_number`. Lock events carry `lock` (`owner`, `reason`, `change`, `expires_at`) instead of `deployment`, and `merge.misplaced` carries `merge` (`pull_request`, `commit`, `expected_branch`, `actual_branch` unless it is not known, and `expected_base_sha` and `actual_base_sha` if it is on the right branch but onto another commit). New fields may appear within version 1. Verify the signature over the raw body before parsing; the scheme matches GitHub's, so tools that verify GitHub webhooks verify these. Answer `2xx`. Each delivery gets up to 4 attempts; `4xx` other than `408` and `429` are not retried.

```python
import hashlib, hmac

def verify(secret: bytes, body: bytes, header: str) -> bool:
    expected = "sha256=" + hmac.new(secret, body, hashlib.sha256).hexdigest()
    return hmac.compare_digest(expected, header)
```

### Headers

`headers` adds request headers, such as a token for a receiver that needs one. Give each a `name` and one of `value`, `value_env` or `value_file`. `value` is for data that is not secret: it is stored in the configuration file and is not covered by the `https` rule below, so put tokens in `value_env` or `value_file`. Values from an environment variable or file are re-read for each delivery, so a rotated token is picked up without a restart, and are never logged. doorstep rejects the configuration when a header name is invalid, repeats another, is `Content-Type`, starts with `X-Doorstep-`, or is one the HTTP client sets itself (`Host`, `Content-Length`, `Transfer-Encoding`, `Connection`, `Upgrade`, `Keep-Alive`, `Proxy-Connection`, `TE`, `Trailer`), or when a `value` contains a line break or other control character; a value read from the environment or a file with one fails that delivery. Headers from `value_env` or `value_file` need an `https` URL unless the host is loopback or `allow_http_auth: true` is set; a URL from `url_env` or `url_file` is checked at startup and again on each delivery. doorstep's own `Content-Type`, `User-Agent` and `X-Doorstep-*` headers always take precedence.

### ntfy

Publish to an [ntfy](https://docs.ntfy.sh/publish/) topic with an access token:

```yaml
notifications:
  - name: phone
    type: webhook
    url: https://ntfy.example.com/doorstep
    headers:
      - name: Authorization
        value_file: /etc/doorstep/secrets/ntfy-authorization
      - name: X-Title
        value: doorstep
      - name: X-Priority
        value: "4"
      - name: X-Tags
        value: rocket
    events: [deploy.failed, deploy.rolled_back]
```

The file holds `Bearer tk_...`. ntfy uses the request body as the message, so it shows the JSON payload; on a server with message templating, add `X-Template: yes` and set `X-Title` and `X-Message` to Go templates over the payload fields, such as `{{.app}}: {{.type}}`.

## GitHub deployments

Each deployment is mirrored as a GitHub deployment on the app's repository, with environment = app name, so commits and the *Environments* page show what runs where. Statuses are `queued`, `in_progress`, `success`, `failure` or `inactive`; failure reasons are never posted. Descriptions name deployments by their number in the app (`doorstep deploy #7`, `Rollback of #6`, `Superseded by #8`), and each status links to the deployment's page. A deploy skipped after it was queued ends `inactive` with `Skipped: no code changes`; a commit skipped before it was queued gets no GitHub deployment. Every deployment that ends leaves its GitHub deployment in a final state: when the final status cannot be posted (GitHub unreachable, or doorstep restarted first), at startup and every 5 minutes doorstep checks up to 50 deployments, newest first, that ended between 2 minutes and 7 days earlier, and posts the final status to any GitHub deployment still `queued` or `in_progress`; a late success becomes `inactive` when a later deployment of the app has succeeded since. It never creates a GitHub deployment for one that ended, and gives up on a deployment when GitHub refuses the status for good. For a promoted app the deployment is created in the GitOps repository, with `ref` the merged commit on `main`. It needs *Deployments* write; set `source.deployments: false` if `on: deployment` workflows should not run.

Gate commit statuses that never reached GitHub are settled on the same schedule, at startup and every 5 minutes; see [gates.md](gates.md#how-gates-behave).
