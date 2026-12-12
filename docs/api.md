# HTTP API

JSON under `/api/v1` on the main listener, authenticated with `Authorization: Bearer <token>` ([install.md](install.md#sign-in-and-tokens)) or a UI session. The CLI calls the same endpoints.

| Endpoint | Role | Does |
| --- | --- | --- |
| `GET /apps/{app}/deployments` | `viewer` | history, newest first |
| `GET /apps/{app}/deployments/{number}` | `viewer` | one deployment with events, gate results, rollbacks and retries |
| `GET /deployments/{id}` | `viewer` | the same, by the deployment's `id` |
| `GET /apps/{app}/queue` | `viewer` | unfinished deployments in run order |
| `GET /locks` | `viewer` | live freezes |
| `GET /apps/{app}/blocks` | `viewer` | active blocks |
| `GET /apps/{app}/pending` | `viewer` | what a [promoted app](promoted-apps.md) would promote next |
| `POST /apps/{app}/deployments` | `deployer` | queue a deploy: `{"commit_sha": "...", "urgent": true, "reason": "..."}` |
| `POST /apps/{app}/deployments/{number}/cancel`, `POST /deployments/{id}/cancel` | `deployer` | cancel: `{"reason": "..."}` |
| `POST /apps/{app}/rollback` | `deployer` | roll back: `{"to_deployment_number": 4, "to_deployment_id": 41, "to_digest": "...", "reason": "...", "confirm_migration_rollback": true}`, all optional and at most one target; promoted apps take no `to_digest` |
| `POST /apps/{app}/blocks` | `deployer` | block: `{"digest": "...", "commit_sha": "...", "reason": "..."}`; a promoted app takes `commit_sha` only |
| `DELETE /apps/{app}/blocks/{digest-or-sha}` | `deployer` | unblock |
| `POST /apps/{app}/lock`, `POST /lock` | `deployer` | freeze an app or everything: `{"reason": "...", "expires_in": "2h"}` or `expires_at` |
| `DELETE /apps/{app}/lock`, `DELETE /lock` | `deployer` | release a freeze |
| `POST /apps/{app}/commits/{sha}/gates/{gate}` | `reporter` | report an [external gate](gates.md#external) by commit |
| `POST /deployments/{id}/gates/{gate}` | `reporter` | report an external gate by deployment |

Behaviour behind each action is in [operating.md](operating.md). A manual deploy must name a commit reachable from the app's branch; merging stays the approval. Repeating a deploy of a commit already queued returns that deployment with `"created": false`. A created deploy or rollback answers with `Location` set to its `/apps/{app}/deployments/{number}` path. A rollback answers with the new `deployment`, the `rolled_back` one, the `to` deployment whose version it restores, `block`, `cancelled` and `cancelled_numbers`, and `migrations`.

## Deployment numbers

Every deployment has a `number`, counted from 1 per app in the order deployments were created: an app's first deployment is #1. The web UI, the CLI, notifications and GitHub show it as `#<number>`. Each deployment also has an `id`, unique across all apps, which doorstep uses internally and writes into `Doorstep-Deployment` trailers, pull request branch names and staging environment names. Either names a deployment in the API: `/apps/{app}/deployments/{number}` or `/deployments/{id}`. For an app deployed to more than one environment, `GET /apps/{app}/deployments`, `GET /apps/{app}/deployments/{number}` and `POST /apps/{app}/deployments/{number}/cancel` take `environment`; without it they look in the default one. The two by-number routes answer `400` to any other query parameter, as do `GET /deployments/{id}` and `GET /apps/{app}/pending`, which take none. Every other route ignores query parameters; an app's blocks, lock, deploy and rollback routes act on its default environment.

## History filters

`GET /apps/{app}/deployments` takes `environment`, `state`, `kind`, `commit`, `digest` (which deployment shipped this digest?), `limit` (1 to 200, default 50) and `cursor` (the previous page's `next_cursor`). Unknown or invalid parameters are `400`.

A deployment has `id`, `number`, `app`, `environment`, `kind` (`deploy` or `rollback`), `state`, `trigger` (`source`, `requested_by`), `commit`, `change` (what the deployment changes: the commit's first line as `subject`, and `pull_number` and `pull_title` of the pull request merged into the app's branch that made it; omitted when it was not recorded), `image` (`repository`, `tag`, `digest`, `previous_digest`), `content_version` (for a promoted app, a hash of the content of its paths), `gitops.commit_sha` (the pin or promotion commit), `argocd.revision`, `failure_reason`, `migration` and `migration_reason` (a release flagged as not safely reversible, and why), `skip_reason` (why a `skipped` deployment did not deploy), links (`parent_id` for retries, `rollback_of_id`, `superseded_by_id`, each with its `parent_number`, `rollback_of_number` or `superseded_by_number`) and timestamps. Empty fields are omitted; ignore unknown ones.

A block has `id`, `digest` and/or `commit`, `reason`, `created_by`, the `deployment_id` and `rollback_id` that created it (and `rollback_number`), `recorded_in_git`, `retired` with, when true, `retired_at` and `retired_by_number`, the succeeded automatic deploy that retired it ([operating.md](operating.md#blocks)), and, for a promoted app, `files`: each file of the blocked change with its blocked `blob`, or `deleted`. Such a block holds back a merge while every one of those files still has that content.

## Queue entries

`GET /apps/{app}/queue` returns `app`, `depth` (entries not in flight) and `entries` in run order, each with `position`, `deployment_id`, `deployment_number`, `environment`, `kind`, `state`, `priority`, `commit_sha`, `source`, `requested_by`, `enqueued_at`, `available_at`, `attempts`, `in_flight` and `lease_expires_at`. When nothing of the app is in flight, the entry next in line has `waiting_for` if something holds it, with a `reason`, a readable `message` and the fields of that reason. Only the first reason that applies is given, in this order:

| `reason` | Held by | Fields |
| --- | --- | --- |
| `app_locked` | a [freeze](operating.md#freezing-deploys) of the app | `app`, `owner`, `lock_reason`, `expires_at` |
| `global_freeze` | a global freeze | `owner`, `lock_reason`, `expires_at` |
| `gate_pending` | a pending `before` [gate](gates.md), checked again at `retry_at` | `gate`, `gate_message`, `retry_at` |
| `shared_argocd_application` | another app's deployment sharing its [Argo CD Application](configuration.md#apps-that-share-an-application) | `app`, `deployment_id`, `deployment_number`, `argocd_application` |
| `promote_after` | a promotion of the same merge by an app named in [`promote.after`](promoted-apps.md#promote-in-order): its deployment, or, while it is not queued yet, the app and `commit_sha` with the `timeout_at` when the wait gives up | `app`, `deployment_id`, `deployment_number`, `commit_sha`, `timeout_at` |

When an app freeze and a global freeze both hold it, the one that lasts longer is named: one without an expiry, otherwise the later `expires_at`. Rollbacks are never frozen. Empty fields are omitted.

```json
{"reason": "shared_argocd_application", "app": "grafana", "deployment_id": 41, "deployment_number": 6, "argocd_application": "argocd/monitoring", "message": "waiting for grafana deployment #6, which shares Argo CD Application argocd/monitoring"}
{"reason": "app_locked", "app": "blog", "owner": "user:alice", "lock_reason": "database maintenance", "expires_at": "2026-12-05T14:00:00Z", "message": "waiting for the lock on blog held by user:alice: database maintenance, until 2026-12-05T14:00:00Z"}
{"reason": "gate_pending", "gate": "window", "gate_message": "outside the deploy window", "retry_at": "2026-12-05T12:01:00Z", "message": "waiting for before gate window: outside the deploy window, retried at 2026-12-05T12:01:00Z"}
{"reason": "promote_after", "app": "controller", "deployment_id": 57, "deployment_number": 12, "commit_sha": "...", "message": "waiting for controller deployment #12 to finish first (promote.after)"}
```

The deployment of that queued entry has the same `waiting_for` next to `deployment`. If doorstep cannot work out the reason, the queue and the deployment are returned without it.

## Promoted apps

`GET /apps/{app}/pending` lists the files under `promote.paths` that differ between the `main` commit `deploy/<app>` carries and the head of `main`, leaving out [ignored files](configuration.md#commits-that-change-nothing-deployable):

```json
{"app": "ntfy", "deploy_branch": "deploy/ntfy", "deploy_head": "...", "carries": {"repository": "example-user/homelab", "sha": "..."}, "main_branch": "main", "main_head": "...", "files": ["kubernetes/apps/ntfy/app.yaml"], "truncated": false}
```

`files` is empty when nothing is pending, and lists at most 100 files; `truncated` is `true` when more may differ than are listed. `deploy_head` and `carries` are omitted while `deploy/<app>` does not exist, and `carries` also when its head is someone else's commit that is not on `main`. The answer is cached for 30 seconds, and when GitHub cannot be read the last answer is returned. An app that is not promoted is `404`; when GitHub cannot be read and there is no earlier answer it is `503` `unavailable`.

A promoted app's deployment has `pull_request` (`number`, `url`) next to `deployment`: the pull request merged into `main` that made its commit. It is omitted when the commit came from a direct push, or when GitHub cannot be read.

## Errors

```json
{"error": {"code": "rollback_in_progress", "message": "..."}}
```

| Status | Codes |
| --- | --- |
| 400 | `invalid_request` |
| 401, 403 | `unauthorized`, `forbidden` (role too low, or not in a gate's `reporters`) |
| 404 | `not_found` |
| 405 | `method_not_allowed` (the `Allow` header lists the methods the path takes) |
| 409 | `locked`, `blocked`, `no_rollback_target`, `rollback_in_progress`, `migration_confirmation_required`, `commit_not_on_branch`, `not_cancellable`, `deployment_finished`, `gate_not_external`, `gate_not_applicable`, `gate_not_ready`, `gate_decided` |
| 413 | `invalid_request` (the request body is too large) |
| 415 | `unsupported_media_type` (send `Content-Type: application/json`) |
| 500 | `internal` |
| 503 | `contended`, `unavailable`: retry after `Retry-After` |

Conflicts carry the object in the way, such as `lock`, `block` or `deployment`.
