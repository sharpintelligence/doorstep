# Locks

A freeze lock stops new deploys from starting, for one app or for every app, while something must not race with a deploy: a migration, an incident, a holiday. A lock has an owner, a reason and an optional expiry. Decision record: [ADR 0004](decisions/0004-freeze-locks.md).

For freezes on a timetable (weekends, holidays), use a [`schedule` gate](gates.md#schedule) with `deny` windows instead of locking by hand.

## What a freeze blocks

- **Queued deploys of the scope do not start.** A `queued` deployment of kind `deploy` is not claimed while an app freeze or the global freeze covers it.
- **Intake continues.** Webhooks, the API and the CLI still queue deploys. When the freeze ends the queue resumes in order; a frozen head holds the deploys behind it.
- **Deploys in progress finish**, including after a worker crash. Stopping half way would leave git and the cluster between two versions.
- **Rollbacks are never blocked.** They are claimed under a freeze and, at higher priority, run ahead of the frozen deploys ([ADR 0002](decisions/0002-rollback-is-a-new-deployment.md)).
- **A freeze is not a block.** A freeze holds every deploy of a scope for a while; a [block](rollback.md#blocks) stops one version until unblocked. To stop newer queued deploys running right after a rollback, freeze the app too.
- **Other apps are unaffected** by an app freeze.

Once a lock request has answered `201`, no deploy it covers starts afterwards: locks and claims are strictly ordered in Postgres ([database.md](database.md#claiming-work)).

## Scope, owner and reason

| Scope | Created by | Blocks |
| --- | --- | --- |
| app | `POST /api/v1/apps/{app}/lock`, `doorstep lock <app>` | queued deploys of that app |
| global | `POST /api/v1/lock`, `doorstep lock --global` | queued deploys of every app |

At most one freeze per app plus one global freeze. They can coexist; both must be released before the app deploys again.

- **Owner**: the caller's authenticated actor (such as `token:ci` or `user:oidc:3f2a`). It cannot be set in the request.
- **Reason**: required, 1 to 500 characters after trimming, no control characters.
- **Expiry**: optional, `expires_in` (Go duration such as `2h`) or `expires_at` (RFC 3339), not both, in the future. Without one, the lock holds until released.

Locking a scope that is already locked fails with `409` and the existing lock; doorstep never steals a lock. Anyone with the `deployer` role can release any freeze, not only its owner, and the release records who did it.

## Expiry

An expired lock stops blocking at its expiry time on the database clock and disappears from listings at once. Its row is cleaned up, with an `expired` audit record and notification, by the next lock of the same scope or by the once-a-minute sweep every replica runs. Unlocking an already expired freeze answers `404`.

## Reminders

Once a lock has been held for `locks.reminder_interval` (default `24h`, `DOORSTEP_LOCK_REMINDER_INTERVAL`, [configuration.md](configuration.md#runtime-settings)), the sweep sends a `reminded` notification, and again every interval while it is held. `0s` disables reminders. Each reminder is sent by exactly one replica; if that replica dies while sending, the reminder is skipped until the next interval.

## Notifications and audit

| Action | When | Notification ([notifications.md](notifications.md#events)) |
| --- | --- | --- |
| `locked` | a freeze was taken | `lock.changed` (acquired) |
| `unlocked` | a freeze was released | `lock.changed` (released) |
| `expired` | an expired freeze was cleaned up | `lock.changed` (released) |
| `reminded` | held for another reminder interval | `lock.reminder` |

- Notifications are sent after the change commits, with a 10 second limit; a failure is logged and never fails the request. A global freeze is announced to every app's targets once.
- Every action is logged at `info`.
- Locking and unlocking write `lock.acquire` and `lock.release` rows to the [audit log](authentication.md#audit-log) in the same transaction, with the actor, role, scope, expiry and, on release, who held the lock and why. The web UI's Audit page filters on them.
- Every change, including expiry and reminders, is also appended to `lock_events` ([database.md](database.md#lock_events)), so history survives after the lock is gone. The web UI's Locks page shows the newest 50.

## Web UI

The [web UI](ui.md) shows live locks on the overview, on each app page and on the Locks page. A deployer can lock and unlock an app from its page and the global lock from the Locks page, with the same validation, conflicts, notifications and audit rows as the API.

## API

Under `/api/v1` on the main listener ([api.md](api.md)), authenticated with a token or session ([authentication.md](authentication.md)). Listing needs `viewer`; locking and unlocking need `deployer`. Request bodies are a single JSON object with only the documented fields. Errors use the usual envelope:

```json
{"error": {"code": "not_found", "message": "blog is not locked"}}
```

| Code | Status | Meaning |
| --- | --- | --- |
| `invalid_request` | `400`, `413` | malformed body, unknown field, invalid reason or expiry; `413` over 64 KiB |
| `unauthorized` | `401` | missing or rejected credentials |
| `forbidden` | `403` | role too low |
| `not_found` | `404` | locking an app not in the configuration, or nothing to unlock |
| `locked` | `409` | already locked; the body also has `lock` |
| `unsupported_media_type` | `415` | a `POST` without `Content-Type: application/json` |
| `contended` | `503` | the lock kept changing hands while this request tried to take it; retry after `Retry-After` |

### `POST /api/v1/apps/{app}/lock` and `POST /api/v1/lock`

```sh
curl -sS -X POST https://doorstep.example.com/api/v1/apps/blog/lock \
  -H "Authorization: Bearer $DOORSTEP_TOKEN" \
  -H 'Content-Type: application/json' \
  -d '{"reason": "database migration", "expires_in": "2h"}'
```

| Field | Required | Description |
| --- | --- | --- |
| `reason` | yes | why deploys are frozen |
| `expires_in` | no | Go duration until expiry |
| `expires_at` | no | RFC 3339 expiry time; not with `expires_in` |

`{app}` must be in the configuration (default environment). `201` with the lock; a global lock has `"scope": "global"` and no `app`, and `expires_at` is `null` without expiry:

```json
{"scope": "app", "app": "blog", "owner": "user:oidc:3f2a", "reason": "database migration", "created_at": "2026-11-23T12:00:00Z", "expires_at": "2026-11-23T14:00:00Z"}
```

Already locked:

```json
{"error": {"code": "locked", "message": "blog is already locked by token:ops: incident 42"}, "lock": {"scope": "app", "app": "blog", "owner": "token:ops", "reason": "incident 42", "created_at": "2026-11-23T11:00:00Z", "expires_at": null}}
```

### `DELETE /api/v1/apps/{app}/lock` and `DELETE /api/v1/lock`

`204`, or `404` when nothing is locked. `{app}` need not be in the configuration, so a freeze on a removed app can still be released (otherwise it would return if the app were added again).

### `GET /api/v1/locks`

Live freezes, the global one first, then apps by name:

```json
{"locks": [
  {"scope": "global", "owner": "token:ops", "reason": "holiday freeze", "created_at": "2026-12-20T17:00:00Z", "expires_at": "2027-01-02T09:00:00Z"},
  {"scope": "app", "app": "blog", "owner": "user:oidc:3f2a", "reason": "database migration", "created_at": "2026-11-23T12:00:00Z", "expires_at": null}
]}
```

## CLI

```sh
export DOORSTEP_SERVER_URL=https://doorstep.example.com
export DOORSTEP_TOKEN_FILE=~/.config/doorstep/token

doorstep lock blog --reason "database migration" --for 2h
doorstep lock --global --reason "holiday freeze" --until 2027-01-02T09:00:00Z
doorstep locks
doorstep locks -o json
doorstep unlock blog
doorstep unlock --global
```

```text
SCOPE   OWNER           SINCE                 EXPIRES               REASON
global  token:ops       2026-12-20T17:00:00Z  2027-01-02T09:00:00Z  holiday freeze
blog    user:oidc:3f2a  2026-11-23T12:00:00Z  -                     database migration
```

Flags and environment variables: [configuration.md](configuration.md#doorstep-lock-unlock-and-locks).

## For the engine

The queue claim already skips frozen deploys, so the engine does not enforce freezes. The opt-in [`lock` gate](gates.md#lock) only makes a freeze visible as a gate result and a GitHub status.
