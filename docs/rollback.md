# Rollback and blocks

A rollback puts an app back on an earlier good image digest. It is a new deployment of kind `rollback` that re-pins that digest through the usual queue, pin, Argo CD and verification path ([ADR 0002](decisions/0002-rollback-is-a-new-deployment.md)), executed by the [engine](engine.md#rollbacks). It also **blocks** the version it replaced so that version is not deployed again automatically. Blocks live in Postgres and are mirrored to the GitOps repository as commit trailers ([ADR 0009](decisions/0009-blocks-in-postgres-mirrored-to-git.md)).

Rollbacks are requested from the API, the CLI or the [web UI](ui.md), or queued by the engine for apps with `auto_rollback: true` ([Automatic rollbacks](#automatic-rollbacks)).

## Requesting a rollback

```sh
doorstep rollback blog
doorstep rollback blog --to 41 --reason "checkout errors"
doorstep rollback blog --to 41 --confirm-migration-rollback
```

In the web UI, the app page has a Roll back form for the previous good version and a "Roll back to this" action on every successful deployment in the history.

A request is all-or-nothing (one transaction under the app's row lock):

1. **Refuse duplicates.** A rollback already queued or in flight fails the request with `409 rollback_in_progress`. Double clicks are safe.
2. **Find the current version**: the newest deployment that is in flight, `succeeded`, or `failed`/`cancelled` after its pin landed. A deploy stuck in `verifying`, or one that failed after pinning, is exactly what operators roll back. If nothing qualifies: `409 no_rollback_target`.
3. **Pick the target.**
   - Default: the last `succeeded` deployment (by finish time, rollbacks included) with a digest that differs from the current one and is not blocked.
   - `--to <deployment-id>` (API `to_deployment_id`), or `to_digest` (API only): must be a `succeeded` deployment of the same app with a different, unblocked digest. A blocked target fails with `409 blocked`, anything else with `400 invalid_request`.
   - Git still decides what is actually pinned when the rollback runs.
4. **Check for migrations.** A rollback across a release flagged as containing database migrations needs confirmation, or it fails with `409 migration_confirmation_required` and changes nothing ([Migration-aware releases](#migration-aware-releases)).
5. **Cancel what it replaces**: the current deployment if still in flight, and queued deploys of the blocked commit. Other queued deploys (newer merges) run after the rollback; to stop them, [freeze the app](locks.md).
6. **Queue the rollback** at priority `rollback` (200), ahead of everything else, with the target's commit and digest preset. The engine never resolves a tag for a rollback. It is queued even when the target is already pinned: the pin is then a no-op, but the rollback still waits for Argo CD and leaves a history row. A confirmed rollback across migrations is itself flagged `migration: true`, so a [`backup` gate](gates.md#backup) with `apply_to_rollbacks` runs before it.
7. **Block the replaced version** with the given reason, or `rolled back by <actor>`.
8. **Audit** a `rollback.request` row.

If the deployments keep changing under the request, it is retried up to three times, then fails with `503 contended` and `Retry-After: 1`.

Every accepted request increments `doorstep_rollbacks_total{reason="manual"}`; automatic ones count as `gate_failed` or `sync_failed` ([metrics.md](metrics.md)).

## Blocks

A block means "do not deploy this version of this app automatically". It is keyed on the image digest, the commit SHA, or both, and matches on either.

- A rollback blocks the replaced digest and, unless it equals the target's commit, its commit. A deploy cancelled before its digest was resolved gets a commit-only block.
- `doorstep block <app> <digest|commit> --reason <text>`, or the Block form in the web UI, blocks by hand. The reason is required.
- One active block per digest and one commit-only block per commit. Blocking an already-blocked version extends or returns the existing block (`200` instead of `201`, no audit row).

Blocks never stop rollbacks. They stop automatic deploys in two places:

- **Intake** does not queue a green commit whose SHA is blocked; it logs `commit is blocked; not enqueued` and leaves the commit open. The check is atomic with the enqueue, so it cannot race with a rollback.
- **The engine** fails a deploy whose resolved digest is blocked, before pinning. This catches deploys from other paths and rebuilt images of an unblocked commit.

The default rollback target skips blocked digests, so "v3 rolled back, then v2 rolled back" lands on v1, not the blocked v3.

### Unblocking

```sh
doorstep blocks blog
doorstep unblock blog sha256:4f1c...
doorstep unblock blog 0123456789abcdef0123456789abcdef01234567
```

`unblock` clears every active block matching the digest or commit and audits `block.clear`. It deploys nothing: a refused commit is queued by the next check event or poll if it is still the green branch head. To deploy an older version, roll back to it with `--to`.

### Blocks in git

Postgres is the source of truth: a block or unblock takes effect at once. Git is an eventually consistent mirror, so the GitOps history alone still shows which digests must not be deployed:

- Pending blocks and unblocks of an app ride on its next pin commit as `Doorstep-Block` and `Doorstep-Unblock` trailers ([gitops.md](gitops.md#commit-messages)). A rollback's own pin commit usually carries the block of the digest it replaces.
- No empty commits are made. When the rollback target is already pinned, the block waits for the app's next pin commit. A block on an app that is never pinned again exists only in Postgres.
- Commit-only blocks are not mirrored; the trailers have no commit form.
- The API's `recorded_in_git` says whether a block has reached git. A lagging unblock is safe: until it lands, git still says "blocked".

## Migration-aware releases

Rolling back a release that contained database migrations puts old code on a migrated schema, which may not work, so doorstep makes it an explicit decision. Opt in per app ([configuration.md](configuration.md#migrations), [ADR 0015](decisions/0015-migration-aware-releases.md)).

### Detection

```yaml
apps:
  - name: blog
    migrations:
      labels: [db-migration]
      trailer: true
```

A commit is a migration when:

- a **merged** pull request into the app's branch, returned by GitHub's `commits/{sha}/pulls`, carries one of `labels` (case-insensitive); or
- `trailer` is on (the default once `migrations` is set) and the message has a line `Doorstep-Migration: true` or `yes` (case-insensitive; list markers and trailing whitespace are tolerated, so it survives squash merges).

The flag covers the **whole release**, not just the head commit, because batching means a migration merged just before another pull request may never get a deployment of its own:

| Situation | What is inspected |
| --- | --- |
| no earlier deploy, or the head is the earlier commit | the head commit |
| compare is `behind` or `identical`, or `404` (force push) | the head commit |
| more than 50 commits since the previous deploy | nothing: flagged conservatively (`52 commits since the last release, too many to inspect`) |
| otherwise | every commit since the app's previous deploy |

Flags of earlier deploys that never reached the cluster (still queued, superseded, or failed before pinning) carry forward to the new release (`unreleased migration in deployment 44; ...`). This errs towards an extra backup, never a missed one.

Detection runs in intake when a commit's checks turn green. **If GitHub or the database cannot be read, the commit is not queued**: intake logs `reading migration flags failed; not enqueued`, increments `doorstep_migration_detection_failures_total{app}` ([metrics.md](metrics.md)) and retries on the next check event or poll. A persistent error (for example the GitHub App lacks *Pull requests: read*) holds every deploy of the app until fixed, so alert on `increase(doorstep_migration_detection_failures_total[15m]) > 0`.

The result is stored on the deployment as `migration` and `migration_reason` (at most 200 characters), such as `label db-migration on #12 (abc1234); trailer Doorstep-Migration in def5678`. Manual deploys from the API, CLI and UI are flagged the same way.

### What counts as crossing

A rollback crosses a migration when a flagged `deploy` of the app was created after the target's commit was first queued, is not of the target's commit, and is no newer than the current deployment. Rollback rows never count. For example:

1. v1, then v2 (flagged): rolling back to v1 crosses v2.
2. After that rollback, v3 deploys: rolling back to v1 again still crosses v2.
3. Rolling back **to** v2 crosses nothing: the schema already has v2's migration.

The check is conservative: it counts flagged deployments that never reached the cluster too, so the prompt may name a deployment that never ran itself.

### Confirmation

Without confirmation a crossing rollback fails:

```json
{
  "error": {"code": "migration_confirmation_required", "message": "rolling back to deployment 41 crosses database migrations in deployment 44 (label db-migration on #12 (abc1234)); the old version may not work with the migrated schema. Confirm with confirm_migration_rollback=true (API) or --confirm-migration-rollback (CLI)"},
  "to": {"id": 41, "...": "..."},
  "migrations": [{"id": 44, "migration": true, "migration_reason": "label db-migration on #12 (abc1234)", "...": "..."}]
}
```

Repeat with `"confirm_migration_rollback": true` or `--confirm-migration-rollback`; in the web UI, a confirmation page lists the crossed deployments. The `deployer` role is enough. `rollback_in_progress`, `no_rollback_target` and `blocked` are checked first. A confirmed rollback audits `migration_confirmed` and `migration_deployment_ids`.

### Automatic rollbacks and migrations

An automatic rollback never crosses a migration. If the target would cross a flagged release (the failing deploy included), nothing is queued or blocked; the deploy fails with `; automatic rollback withheld: release contains database migrations; roll back with --confirm-migration-rollback` and `deploy.failed` names the flagged deployments. A person decides.

### Backup before deploy

A [`backup` gate](gates.md#backup) asks your webhook to back the database up before a flagged release is pinned (`when: migration`, the default), or before every deploy (`when: always`); for rollbacks only with `apply_to_rollbacks: true`.

## Automatic rollbacks

Off by default; opt in per app with `auto_rollback: true` ([configuration.md](configuration.md#apps), [ADR 0020](decisions/0020-automatic-rollback.md)).

A deploy that does not become healthy is first [retried on the same pin](engine.md#retry-before-rollback). An automatic rollback follows only a failure marked `rollback_eligible`: a deploy (never a rollback, which prevents loops) that failed in `syncing` or `verifying` after pinning because retries ran out, the failure was version-caused, or an after gate failed. Configuration failures, failures because a newer release was waiting, before-gate failures and resolve or pin failures never roll back automatically. Retries are passive, so for a pod crash-looping on a bad node or a failed sync they mostly delay the rollback ([What a retry cannot fix](engine.md#what-a-retry-cannot-fix)).

On an eligible failure, in one transaction:

1. A rollback already queued or in flight: the deploy just fails (`rollback_in_progress`).
2. Pick the newest `succeeded`, unblocked deployment with a digest. None: `no_target`. Same digest as the failing deploy (a docs-only rebuild, an already-current pin): `same_version`, nothing rolled back or blocked.
3. Any crossed migration, the failing deploy included: `withheld_migrations` ([above](#automatic-rollbacks-and-migrations)).
4. Queue the rollback (source `system`, `requested_by` `system:doorstep`).
5. Fail the deploy; its `failed` event names the rollback ([engine.md](engine.md#automatic-rollback)). If someone cancelled or rolled it back by hand meanwhile, everything is undone.
6. Cancel queued deploys of the blocked commit. Other queued deploys run after the rollback.
7. Block the replaced version (`created_by` `system:doorstep`, reason `automatic rollback of deployment 42: <failure>`, at most 500 characters).
8. Audit `rollback.request` as `system:doorstep` with `"automatic": true` and `"trigger": "gate_failed"` or `"sync_failed"`.

Outcomes other than `queued` write only the failed deploy. Every outcome appears in the `failed` event's `auto_rollback` object and the `deploy.failed` message, so an eligible failure is never silently ignored. Notifications are as for a manual rollback: `deploy.failed`, `deploy.queued` for the rollback, `deploy.cancelled`, then `deploy.started` and `deploy.rolled_back` (or `deploy.failed`).

### The late-pin race

A rollback cancels an in-flight deploy in Postgres at once, but a worker already writing its pin can still land it for up to one heartbeat interval, after the rollback's own pin. So before a rollback succeeds the engine pins its digest again: if it is still pinned nothing is written; if a late pin replaced it, the engine writes it back, waits for Argo CD and re-runs the after gates, bounded by the 1 hour verify deadline ([engine.md](engine.md#error-classification-and-deadlines)). The interrupted worker closes its own pull request when it sees it was cancelled.

## API

Under `/api/v1/apps/{app}`, using the [error envelope](api.md#conventions). Changes are audited in the same transaction.

### `POST /api/v1/apps/{app}/rollback`

Role `deployer`. The body is optional (empty or `{}` is a one-click rollback); a non-empty body must be `application/json`.

```json
{"to_deployment_id": 41, "reason": "checkout errors", "confirm_migration_rollback": true}
```

| Field | Type | Notes |
| --- | --- | --- |
| `to_deployment_id` | integer | roll back to this succeeded deployment |
| `to_digest` | string | roll back to the newest succeeded deployment with this digest; not with `to_deployment_id` |
| `reason` | string | optional, at most 500 characters, no control characters; recorded on the block |
| `confirm_migration_rollback` | boolean | confirms crossing migration releases; ignored when nothing is crossed |

`201 Created` with `Location: /api/v1/deployments/{id}`:

```json
{
  "deployment": {"id": 43, "kind": "rollback", "state": "queued", "rollback_of_id": 42, "...": "..."},
  "rolled_back": {"id": 42, "kind": "deploy", "state": "cancelled", "...": "..."},
  "block": {"id": 7, "app": "blog", "digest": "sha256:...", "commit": {"repository": "example-user/blog", "sha": "..."}, "reason": "checkout errors", "created_by": "user:oidc:3f2a", "deployment_id": 42, "rollback_id": 43, "created_at": "2026-11-24T12:00:00Z", "recorded_in_git": false},
  "cancelled": [42],
  "migrations": []
}
```

`deployment` and `rolled_back` use the [deployment fields](api.md#deployment-fields). `block` is `null` when nothing was blocked; `migrations` lists crossed flagged deployments of a confirmed rollback.

| Status | Code | When |
| --- | --- | --- |
| 400 | `invalid_request` | both target fields, a malformed digest or reason, or an explicit target that is of another app, not succeeded, without a digest or equal to the current version |
| 404 | `not_found` | the app is not configured |
| 409 | `no_rollback_target` | nothing deployed, or no earlier successful, unblocked digest |
| 409 | `rollback_in_progress` | a rollback is queued or in flight; the body has `deployment` |
| 409 | `blocked` | the explicit target is blocked; the body has `block` |
| 409 | `migration_confirmation_required` | crosses flagged releases without confirmation; the body has `to` and `migrations` |
| 503 | `contended` | deployments kept changing; retry after `Retry-After` |

### `GET /api/v1/apps/{app}/blocks`

Role `viewer`. `200 {"blocks": [...]}`, active blocks newest first. A block has `id`, `app`, `environment`, `digest` (absent for commit-only), `commit` (`repository` when known, `sha`; absent for digest-only), `reason`, `created_by`, `deployment_id` and `rollback_id` when set, `created_at` and `recorded_in_git`.

### `POST /api/v1/apps/{app}/blocks`

Role `deployer`. Body `{"digest": "sha256:...", "commit_sha": "...", "reason": "..."}`: at least one of `digest` and `commit_sha`, and a reason (required, at most 500 characters). `201` with the new block (audited `block.create`), or `200` with the existing one. `400 invalid_request` for a missing or malformed field, `404` for an unknown app.

### `DELETE /api/v1/apps/{app}/blocks/{ref}`

Role `deployer`. `ref` is a `sha256:` digest or a 40-character lowercase commit SHA. `200 {"blocks": [...]}` with the cleared blocks (`cleared_at`, `cleared_by`), audited `block.clear`; `404 not_found` when nothing matches; `400 invalid_request` for a malformed ref. Works for apps removed from the configuration.

## CLI

| Command | Does |
| --- | --- |
| `doorstep rollback <app> [--to <deployment-id>] [--reason <text>] [--confirm-migration-rollback] [-o table\|json]` | requests a rollback |
| `doorstep block <app> <digest\|commit> --reason <text>` | blocks a version |
| `doorstep unblock <app> <digest\|commit>` | clears matching blocks |
| `doorstep blocks <app> [-o table\|json]` | lists active blocks |

They call the API above; flags and environment variables are in [configuration.md](configuration.md#doorstep-rollback-block-unblock-and-blocks).

```sh
$ doorstep rollback blog --reason "5xx after the checkout change"
rollback 43 queued for blog: ghcr.io/example-user/blog@sha256:1111aaaa2222 (reverting deployment 42); blocked sha256:9f8e... (commit 0123...); cancelled 42

$ doorstep blocks blog
ID  DIGEST               COMMIT        BY              SINCE                 IN GIT  REASON
7   sha256:9f8e7d6c5b4a  0123456789ab  user:oidc:3f2a  2026-11-24T12:00:00Z  no      5xx after the checkout change

$ doorstep unblock blog sha256:9f8e7d6c5b4a...
unblocked sha256:9f8e... (commit 0123...) for blog
```
