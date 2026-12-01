# HTTP API

JSON under `/api/v1` on the main listener, authenticated with `Authorization: Bearer <token>` ([install.md](install.md#sign-in-and-tokens)) or a UI session. The CLI calls the same endpoints.

| Endpoint | Role | Does |
| --- | --- | --- |
| `GET /apps/{app}/deployments` | `viewer` | history, newest first |
| `GET /apps/{app}/skipped` | `viewer` | commits skipped because they changed only ignored paths, newest first |
| `GET /deployments/{id}` | `viewer` | one deployment with events, gate results, rollbacks and retries |
| `GET /apps/{app}/queue` | `viewer` | unfinished deployments in run order |
| `GET /locks` | `viewer` | live freezes |
| `GET /apps/{app}/blocks` | `viewer` | active blocks |
| `POST /apps/{app}/deployments` | `deployer` | queue a deploy: `{"commit_sha": "...", "urgent": true, "reason": "..."}` |
| `POST /deployments/{id}/cancel` | `deployer` | cancel: `{"reason": "..."}` |
| `POST /apps/{app}/rollback` | `deployer` | roll back: `{"to_deployment_id": 41, "to_digest": "...", "reason": "...", "confirm_migration_rollback": true}`, all optional |
| `POST /apps/{app}/blocks` | `deployer` | block: `{"digest": "...", "commit_sha": "...", "reason": "..."}` |
| `DELETE /apps/{app}/blocks/{digest-or-sha}` | `deployer` | unblock |
| `POST /apps/{app}/lock`, `POST /lock` | `deployer` | freeze an app or everything: `{"reason": "...", "expires_in": "2h"}` or `expires_at` |
| `DELETE /apps/{app}/lock`, `DELETE /lock` | `deployer` | release a freeze |
| `POST /apps/{app}/commits/{sha}/gates/{gate}` | `reporter` | report an [external gate](gates.md#external) by commit |
| `POST /deployments/{id}/gates/{gate}` | `reporter` | report an external gate by deployment |

Behaviour behind each action is in [operating.md](operating.md). A manual deploy must name a commit reachable from the app's branch; merging stays the approval. Repeating a deploy of a commit already queued returns that deployment with `"created": false`.

## History filters

`GET /apps/{app}/deployments` takes `environment`, `state`, `kind`, `commit`, `digest` (which deployment shipped this digest?), `limit` (1 to 200, default 50) and `cursor` (the previous page's `next_cursor`). Unknown or invalid parameters are `400`.

A deployment has `id`, `app`, `environment`, `kind` (`deploy` or `rollback`), `state`, `trigger` (`source`, `requested_by`), `commit`, `image` (`repository`, `tag`, `digest`, `previous_digest`), `gitops.commit_sha` (the pin commit), `argocd.revision`, `failure_reason`, `migration`, `migration_reason`, links (`parent_id` for retries, `rollback_of_id`, `superseded_by_id`) and timestamps. Empty fields are omitted; ignore unknown ones.

`GET /apps/{app}/skipped` takes `limit` (1 to 200, default 50) and `cursor` (the previous page's `next_cursor`) and returns `{"items": [...], "next_cursor": "..."}`, each item with `commit`, `reason`, `pushed_by` and `skipped_at`.

## Errors

```json
{"error": {"code": "rollback_in_progress", "message": "..."}}
```

| Status | Codes |
| --- | --- |
| 400 | `invalid_request` |
| 401, 403 | `unauthorized`, `forbidden` (role too low, or not in a gate's `reporters`) |
| 404 | `not_found` |
| 409 | `locked`, `blocked`, `no_rollback_target`, `rollback_in_progress`, `migration_confirmation_required`, `commit_not_on_branch`, `not_cancellable`, `deployment_finished`, `gate_not_external`, `gate_not_applicable`, `gate_not_ready`, `gate_decided` |
| 415 | `unsupported_media_type` (send `Content-Type: application/json`) |
| 503 | `contended`, `unavailable`: retry after `Retry-After` |

Conflicts carry the object in the way, such as `lock`, `block` or `deployment`.
