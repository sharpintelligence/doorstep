# Deploy queue

Every deploy and rollback waits in a durable per-app queue in Postgres. Deploys of one app run one at a time, in order; several merged commits can collapse into one deploy; urgent deploys jump ahead of routine ones. Decision record: [ADR 0003](decisions/0003-queue-batching-and-urgent.md); SQL and schema: [database.md](database.md#claiming-work).

## Priorities

| Priority | Value | Used for |
| --- | --- | --- |
| `normal` | 0 | deploys from merges, polls, the API, the web UI and the CLI |
| `urgent` | 100 | hotfixes: `"urgent": true` in `POST /api/v1/apps/{app}/deployments`, `doorstep deploy --urgent`, or the Urgent box in the web UI |
| `rollback` | 200 | rollbacks, always ([ADR 0002](decisions/0002-rollback-is-a-new-deployment.md)) |

## Order

Each app's queue runs:

1. **In flight first.** A started deployment (`resolving`, `pinning`, `syncing`, `verifying`) runs before anything queued, even after its worker crashed. Jumping the queue means running *next*, never preempting.
2. **Priority**, highest first.
3. **Deployment id**, oldest first. Enqueue order stands in for commit order; GitHub is not asked about ancestry.

To compare commits, batching uses when each commit was **first seen** (the lowest deployment id with that SHA), so a redeploy of an old commit is never treated as newer than commits that arrived after it.

Only the head of an app's queue can be claimed, and only while no other entry of the app holds a lease. Different apps run in parallel.

## Batching

When a `queued` deploy is claimed, the queue looks at the first `deploy.max_batch` deploys at the same priority (the head included). The newest commit among them runs; the others become `superseded` (`superseded by deployment <id>`).

With `max_batch: 3` and `c1`…`c5` queued, the first claim deploys `c3` and supersedes `c1` and `c2`; the next deploys `c5` and supersedes `c4`. `max_batch: 1` deploys every commit. The limit is per app (`apps[].deploy.max_batch`, default 10, range 1 to 100, [configuration.md](configuration.md#apps)); apps removed from the configuration use 1.

Rollbacks and resumed in-flight deployments are never batched.

## Urgent deploys

An urgent deploy outranks every normal deploy of its app. When claimed, it also supersedes **every** queued normal deploy of a commit first seen before it, regardless of `max_batch`, so a hotfix `c5` is not followed by a deploy of `c4` that silently reverts it. Normal deploys queued after it stay queued and run next.

An urgent redeploy of an older commit supersedes nothing newer: with `c9` and `c10` queued, an urgent redeploy of `c8` runs first and `c9`, `c10` still deploy afterwards. Urgent deploys batch among themselves like normal ones. An urgent deploy never interrupts one in flight.

The rule in one sentence: batch within the head's priority, then supersede older deploys of lower priority. Rollbacks are never superseded and never supersede anything.

## Enqueueing and deduplication

- A deploy is idempotent per app and commit: while a deploy of that SHA is queued or in flight, a new request returns it instead of queueing another. Webhook redeliveries and a poll racing a webhook never queue a commit twice. A finished deploy does not count, so redeploying an old commit works.
- An urgent request for a commit that is already queued raises it to `urgent` and records `priority raised to urgent`.
- Rollbacks are never deduplicated. A [rollback request](rollback.md) also cancels the in-flight deploy it replaces and queued deploys of the commit it blocks.
- Cancel a queued or running deployment with `POST /api/v1/deployments/{id}/cancel`, `doorstep cancel` or the web UI; the next entry becomes the head.

## Leases

A claim leases the entry to one worker for 60 seconds (database clock), renewed by heartbeats every 20 seconds. A worker that loses its lease must stop. An expired lease is never revived; the entry becomes claimable again, so a crashed replica never wedges an app. A terminal transition deletes the entry in the same transaction ([database.md](database.md#queue_entries)).

## Wake-ups

A trigger on `queue_entries` sends `pg_notify('doorstep_queue', ...)` when entries are added, deleted, released or reprioritised. Each replica listens on one dedicated connection and reconnects with backoff (1 s to 30 s). Notifications only cut latency: the runner also polls every 5 seconds, so doorstep works without `LISTEN`, for example behind PgBouncer in transaction mode.

## Runner

`serve` runs one `queue.Runner` per replica whenever apps are configured, with the [deployment engine](engine.md) as its handler. Only its concurrency is configurable (`engine.concurrency`, default 4); the rest are fixed:

| Setting | Value |
| --- | --- |
| Poll interval | 5 s, plus wake-ups on notifications and finished handlers |
| Lease / heartbeat | 60 s / 20 s |
| Backoff after a handler error | 5 s doubling to 5 minutes, per deployment |
| Release on shutdown | immediate, so another replica takes over without waiting for the lease |

The handler contract: do one idempotent step (or the whole deployment) under the given context; on a terminal state, delete the queue entry in the same transaction; otherwise return, and the runner releases the entry with the requested delay. The engine runs every step it can in one claim and asks for a delay while gates are pending or an image is not pushed yet ([engine.md](engine.md#steps)).

## Observability

- `doorstep_queue_depth`: entries whose deployment is `queued` and not leased, across all apps ([metrics.md](metrics.md)).
- `GET /api/v1/apps/{app}/queue` (role `viewer`): an app's entries in run order ([api.md](api.md)).
- Supersessions and priority changes appear in the deployment events.
