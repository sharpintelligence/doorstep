# HTTP API

The JSON API lives under `/api/v1/` on the main listener (not the metrics listener). Every request authenticates with an API token (`Authorization: Bearer dsp_...`) or a signed-in session ([authentication.md](authentication.md)). A missing or invalid credential gets `401` with `WWW-Authenticate: Bearer`; too low a role gets `403`.

| Endpoint | Role | Docs |
| --- | --- | --- |
| `POST /api/v1/apps/{app}/deployments` | `deployer` | [manual deploys](#post-apiv1appsappdeployments) |
| `POST /api/v1/deployments/{id}/cancel` | `deployer` | [cancellation](#post-apiv1deploymentsidcancel) |
| `GET /api/v1/apps/{app}/queue` | `viewer` | [queue](#get-apiv1appsappqueue) |
| `GET /api/v1/apps/{app}/deployments` | `viewer` | [history](#get-apiv1appsappdeployments) |
| `GET /api/v1/deployments/{id}` | `viewer` | [one deployment](#get-apiv1deploymentsid) |
| `POST /api/v1/deployments/{id}/gates/{gate}`, `POST /api/v1/apps/{app}/commits/{sha}/gates/{gate}` | `reporter` | [external gate results](#external-gate-results) |
| `POST`, `DELETE /api/v1/apps/{app}/lock`; `POST`, `DELETE /api/v1/lock` | `deployer` | [locks.md](locks.md#api) |
| `GET /api/v1/locks` | `viewer` | [locks.md](locks.md#api) |
| `POST /api/v1/apps/{app}/rollback` | `deployer` | [rollback.md](rollback.md#api) |
| `GET /api/v1/apps/{app}/blocks` | `viewer` | [rollback.md](rollback.md#api) |
| `POST /api/v1/apps/{app}/blocks`, `DELETE /api/v1/apps/{app}/blocks/{ref}` | `deployer` | [rollback.md](rollback.md#api) |

## Conventions

- JSON responses with `Cache-Control: no-store`; timestamps are RFC 3339 UTC.
- Errors use one envelope: `{"error": {"code": "not_found", "message": "app is not configured"}}`.

| Status | Code | When |
| --- | --- | --- |
| 400 | `invalid_request` | malformed or invalid request |
| 401 | `unauthorized` | missing or invalid credentials |
| 403 | `forbidden` | role too low, or not in a gate's `reporters` |
| 404 | `not_found` | unknown resource, API path, or (manual deploy) commit |
| 405 | `method_not_allowed` | wrong method; see `Allow` |
| 409 | `locked` | app or global scope already frozen |
| 409 | `no_rollback_target` | nothing to roll back, or no earlier good, unblocked version |
| 409 | `rollback_in_progress` | a rollback is already queued or running; body has `deployment` |
| 409 | `blocked` | the rollback target or deploy commit is blocked; body has `block` |
| 409 | `commit_not_on_branch` | the deploy commit is not reachable from the app's branch |
| 409 | `not_cancellable` | the deployment already finished |
| 409 | `gate_not_external` | the gate is not of type `external` |
| 409 | `deployment_finished` | the deployment is terminal |
| 409 | `gate_not_applicable` | a rollback, and the gate lacks `apply_to_rollbacks` |
| 409 | `gate_not_ready` | after-gate reported before `verifying`; retry after `Retry-After` |
| 409 | `gate_decided` | the gate already has a different final verdict |
| 409 | `migration_confirmation_required` | rollback crosses migration releases without `confirm_migration_rollback`; body has `to` and `migrations` ([rollback.md](rollback.md#confirmation)) |
| 415 | `unsupported_media_type` | body is not `application/json` |
| 500 | `internal` | anything else; details are logged only |
| 503 | `contended` | state changed while the request ran; retry after `Retry-After` |
| 503 | `unavailable` | GitHub or migration detection failed; nothing queued; retry after `Retry-After` |

## Manual deploys and cancellation

The API, [web UI](ui.md) and CLI (`doorstep deploy`, `doorstep cancel`) share one service ([ADR 0019](decisions/0019-manual-deploys-and-cancellation.md)). Both endpoints need `deployer`, record `trigger.source` `api` and write a `deploy.request` or `deploy.cancel` [audit](authentication.md#audit-log) row in the same transaction.

### `POST /api/v1/apps/{app}/deployments`

```json
{"commit_sha": "3f1c0d9e8b7a6f5e4d3c2b1a09f8e7d6c5b4a392", "urgent": true, "reason": "checkout hotfix"}
```

| Field | Meaning |
| --- | --- |
| `commit_sha` | required: full 40-hex SHA reachable from `source.branch` of `source.repo`. A commit only on another branch, a fork or an open pull request is `409 commit_not_on_branch`: merging stays the approval ([ADR 0001](decisions/0001-go-and-core-design.md)) |
| `urgent` | queue at urgent priority ([queue.md](queue.md#priorities)) |
| `reason` | optional, for the audit row; at most 500 characters |

The release is flagged for migrations exactly as a merge would be ([rollback.md](rollback.md#migration-aware-releases)), then a block on the commit refuses it (`409 blocked`). If GitHub or migration detection fails, nothing is queued: `503 unavailable`, `Retry-After: 5`. Required checks are not evaluated now; the `checks` before-gate still applies when the deploy starts.

`201` returns the deployment with `Location`. If the same commit is already queued or running, the answer is `200` with that deployment and `created: false`, and `urgent` raises its priority if still queued.

```json
{"deployment": {"id": 52, "app": "blog", "kind": "deploy", "state": "queued", "trigger": {"source": "api", "requested_by": "user:oidc:alice"}}, "created": true}
```

### `POST /api/v1/deployments/{id}/cancel`

Cancels an unfinished deployment of either kind. Optional body: `{"reason": "wrong commit"}`. The worker stops at its next step and closes its pull request, if any. A version already pinned stays pinned until a rollback or newer deploy replaces it.

`200` returns `{"deployment": {...}}`. Unknown id `404`; finished `409 not_cancellable`; state kept changing `503 contended`.

## `GET /api/v1/apps/{app}/queue`

An app's unfinished deployments in run order: in flight, then priority, then oldest ([queue.md](queue.md#order)). `404` if the app is neither configured nor has queue entries.

```json
{
  "app": "blog",
  "depth": 1,
  "entries": [
    {
      "position": 1,
      "deployment_id": 41,
      "environment": "prod",
      "kind": "deploy",
      "state": "syncing",
      "priority": "normal",
      "commit_sha": "4c1d0c3f6a8e2b9d7e5f3a1c0b9d8e7f6a5b4c3d",
      "source": "webhook",
      "requested_by": "octocat",
      "enqueued_at": "2026-11-23T10:02:11Z",
      "available_at": "2026-11-23T10:02:11Z",
      "attempts": 2,
      "in_flight": true,
      "lease_expires_at": "2026-11-23T10:05:40Z"
    }
  ]
}
```

| Field | Meaning |
| --- | --- |
| `depth` | entries waiting, not in flight |
| `position` | 1-based, per environment |
| `priority` | `normal`, `urgent`, `rollback`, or a number |
| `available_at` | in the future while backing off after a failure |
| `attempts` | times claimed |
| `in_flight` | started, or a worker holds a live lease |
| `lease_expires_at` | live lease expiry, else `null` |

## Deploy history

Every deployment records its lineage: app commit, image tag and digest, the digest it replaced, the GitOps commit that pinned it, the Argo CD revision, gate results, outcome and trigger. Rollbacks and retries are their own deployments pointing back ([ADR 0002](decisions/0002-rollback-is-a-new-deployment.md)). The CLI equivalents are [`doorstep deployments` and `doorstep deployment`](configuration.md#doorstep-deployments-and-deployment).

### `GET /api/v1/apps/{app}/deployments`

Newest first. An unknown or never-deployed app returns an empty list.

| Parameter | Meaning |
| --- | --- |
| `environment` | only this environment |
| `state` | states, repeated or comma-separated |
| `kind` | `deploy`, `rollback`; repeated or comma-separated |
| `commit` | app commit, 40 lowercase hex |
| `digest` | resolved digest (`sha256:` + 64 lowercase hex): which deployment shipped it |
| `limit` | 1 to 200, default 50 |
| `cursor` | `next_cursor` of the previous page |

Unknown, repeated or invalid parameters are `400`, so a typo never returns unfiltered history. Pagination is keyset on id: `next_cursor` appears only when more exist; pass it back with the same filters. New deployments never shift later pages. The cursor is opaque.

```json
{
  "items": [
    {
      "id": 42,
      "app": "web",
      "environment": "prod",
      "kind": "deploy",
      "state": "succeeded",
      "trigger": {"source": "webhook", "requested_by": "octocat"},
      "commit": {"repository": "acme/web", "sha": "0123456789abcdef0123456789abcdef01234567"},
      "image": {
        "repository": "ghcr.io/acme/web",
        "tag": "0123456789abcdef0123456789abcdef01234567",
        "digest": "sha256:…",
        "previous_digest": "sha256:…"
      },
      "gitops": {"repository": "acme/gitops", "commit_sha": "89abcdef0123456789abcdef0123456789abcdef"},
      "argocd": {"revision": "89abcdef0123456789abcdef0123456789abcdef"},
      "created_at": "2026-03-01T11:00:00Z",
      "updated_at": "2026-03-01T11:05:00Z",
      "started_at": "2026-03-01T11:00:02Z",
      "finished_at": "2026-03-01T11:05:00Z"
    }
  ],
  "next_cursor": "42"
}
```

### `GET /api/v1/deployments/{id}`

One deployment with its timeline, read from one snapshot.

```json
{
  "deployment": {"id": 42, "…": "same shape as a list item"},
  "events": [
    {"id": 1, "type": "transition", "to": "queued", "actor": "octocat", "message": "queued from webhook", "data": {}, "occurred_at": "…"},
    {"id": 3, "type": "note", "actor": "worker-1", "message": "lineage recorded", "data": {"image_digest": "sha256:…"}, "occurred_at": "…"}
  ],
  "events_truncated": false,
  "gates": [
    {"name": "health", "type": "health", "phase": "after", "status": "passed", "message": "Healthy", "evidence": {}, "started_at": "…", "finished_at": "…"}
  ],
  "rollbacks": [],
  "retries": []
}
```

- `events`: the newest 500, oldest first; `events_truncated` when older ones were dropped.
- A [retry](engine.md#retry-before-rollback) is a `syncing → syncing` transition whose `data` holds `retry` (`attempt`, `next_attempt`, `max_attempts`, `delay_ms`, `reason`, `summary`) and `diagnosis`. The `failed` transition's `data` holds `decision` (`transient`, `version_caused`, `retries_exhausted`, `not_retryable`, `retries_disabled`, `newer_release_queued`), `rollback_eligible`, and with automatic rollback `auto_rollback.outcome` (`queued`, `withheld_migrations`, `no_target`, `same_version`, `rollback_in_progress`) ([engine.md](engine.md#automatic-rollback)). Ignore unknown keys.
- `gates`: latest result per gate, by name, with `type` and `phase`.
- `rollbacks`: deployments with `rollback_of_id` = this one; `retries`: those with `parent_id` = this one. Newest first.

## External gate results

An [`external` gate](gates.md#external) waits for another system to post a verdict. Both endpoints need `reporter` or higher and return the stored report.

- `POST /api/v1/deployments/{id}/gates/{gate}`: when the caller knows the deployment id (for example from the [commit status](gates.md#github-commit-statuses) `target_url`).
- `POST /api/v1/apps/{app}/commits/{sha}/gates/{gate}`: when it only knows the commit (40 lowercase hex). It picks the newest unfinished deployment of the app for that commit, in the `default` environment. When a batch deploys only its newest commit, earlier commits answer `404`.

```json
{
  "status": "passed",
  "message": "412 end-to-end tests passed",
  "url": "https://ci.example.com/runs/1234",
  "details": {"suites": 12, "duration_seconds": 431}
}
```

| Field | Required | Meaning |
| --- | --- | --- |
| `status` | yes | `pending`, `passed` or `failed` |
| `message` | no | shown in the UI and commit status; up to 1024 bytes |
| `url` | no | absolute `http(s)` evidence link, up to 2048 bytes, no credentials |
| `details` | no | JSON object up to 32 KiB, stored as evidence |

The body must be `application/json`, at most 64 KiB, with no unknown fields. The response is the stored report plus `deployment_id`, `app`, `gate`, `phase`, `reported_by`, `reported_at` and `updated_at`.

The engine applies the report on its next evaluation of the phase. A `200` for `passed` or `failed` guarantees the gate ends with that verdict; if the gate was decided first (for example by timeout), the report gets `409 gate_decided`. A `200` for `pending` promises nothing.

Rules:

- `pending` may be replaced by any later report. `passed`/`failed` is final: the same verdict again is an idempotent `200` (CI retries are safe); a different one is `409 gate_decided`.
- The gate must be configured for the app (`404`) with type `external` (`409 gate_not_external`).
- If the gate lists `reporters` ([configuration.md](configuration.md#gates)), the caller's actor (`token:<name>` or `user:<provider>:<subject>`) must be listed, whatever its role. Without `reporters`, any `reporter` may report any external gate of any app.
- The deployment must be unfinished (`409 deployment_finished`). Rollbacks accept reports only with `apply_to_rollbacks: true` (`409 gate_not_applicable`).
- An after-gate accepts reports only while the deployment is `verifying` (`409 gate_not_ready`, `Retry-After: 5`), so a verdict about the old version cannot land early. A before-gate accepts them any time before the deployment finishes.
- Each report that changes the stored report writes a `gate.report` audit row.

```sh
doorstep token create --name ci-e2e --role reporter --expires-in 2160h
curl -fsS -X POST \
  -H "Authorization: Bearer $DOORSTEP_TOKEN" \
  -H "Content-Type: application/json" \
  -d '{"status":"passed","message":"e2e green","url":"https://ci.example.com/runs/1234"}' \
  "https://doorstep.example.com/api/v1/apps/blog/commits/$GITHUB_SHA/gates/e2e"
```

## Deployment fields

| Field | Meaning |
| --- | --- |
| `id` | deployment id |
| `app`, `environment` | the target |
| `kind` | `deploy` or `rollback` |
| `state` | see [architecture.md](architecture.md#state-machine-and-concurrency) |
| `trigger.source` | `webhook`, `poll`, `api`, `cli` or `system` ([automatic rollbacks](rollback.md#automatic-rollbacks)) |
| `trigger.requested_by` | who, when known; `system:doorstep` for automatic rollbacks |
| `commit.repository`, `commit.sha` | the app commit |
| `image.repository`, `image.tag` | the requested image |
| `image.digest` | resolved digest; absent until resolved |
| `image.previous_digest` | digest found in git before pinning (git stays authoritative) |
| `gitops.repository`, `gitops.commit_sha` | the pin commit |
| `argocd.revision` | revision Argo CD reported as synced; free text |
| `parent_id` | the deployment this one retries |
| `rollback_of_id` | the deployment this rollback reverts |
| `superseded_by_id` | the newer deployment that replaced it |
| `failure_reason` | why it failed |
| `migration`, `migration_reason` | flagged as containing database migrations, and why, such as `label db-migration on #12 (abc1234)` ([rollback.md](rollback.md#migration-aware-releases)) |
| `created_at`, `updated_at`, `started_at`, `finished_at` | `started_at`: first active; `finished_at`: terminal |

Empty optional fields are omitted. `gitops` and `argocd` are always objects, empty until known.
