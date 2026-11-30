# Database

Postgres holds doorstep's operational state: queue, locks, deployment history, gate results, tokens, sessions and the audit log. Git stays the source of truth for what should run ([ADR 0001](decisions/0001-go-and-core-design.md)). The code is `internal/store`.

## Supported versions and privileges

- Postgres 15 or newer; developed and tested on 18 (CI runs `postgres:18-alpine`).
- The role needs `CONNECT` on the database and `USAGE` and `CREATE` on its schema (normally `public`, or the first `search_path` entry). It owns the tables it creates. No `SUPERUSER`, `CREATEDB` or `CREATEROLE`.
- Advisory locks must be available (they are on standard Postgres).

Connection: `DOORSTEP_DATABASE_URL`, `DOORSTEP_DATABASE_URL_FILE` or `database.url_file` ([configuration.md](configuration.md#database)).

## Migrations

Plain SQL files embedded in the binary (`internal/store/migrations`), applied with [goose](https://github.com/pressly/goose); applied versions are in `goose_db_version`.

- **When.** `doorstep serve` applies pending migrations before it listens, so it is never ready on an old schema. `doorstep migrate` applies them on demand (for example as a Job); `doorstep migrate status` lists them.
- **Forward-only.** Only `-- +goose Up`. Undo with a new migration. Each file runs in its own transaction.
- **Naming.** `NNNNN_description.sql`, strictly increasing.
- **Concurrent starts** are safe: a per-schema advisory lock makes one replica migrate while the others wait (up to two minutes) and then find nothing pending.
- **Newer schema.** If the database is ahead of the binary (the previous release during a rolling update, or after a downgrade), the binary starts in one-release compatibility mode when its newest migration is at least the floor in [`schema_compatibility`](#schema_compatibility). It applies nothing and logs `database schema is newer than this binary; running in one-release compatibility mode`. Otherwise it refuses with `database schema is newer than this doorstep binary` and touches nothing. Binaries before migration `00012` always refuse a newer schema.

### Adding a migration

- Never edit a merged migration; add a new one.
- Enumerations are `text` with a named `CHECK`; add the value to the matching `core` constant list in the same change (schema tests insert every `core` value).
- Name constraints and indexes explicitly (`<table>_<column>_check`, `<table>_<columns>_idx`).
- Avoid rewriting or long-locking large tables; `CREATE INDEX CONCURRENTLY` needs its own `-- +goose NO TRANSACTION` file.
- Every foreign key needs an index leading with its column (a schema test checks this).
- Tables with `updated_at` attach the `set_updated_at()` trigger.
- Keep the previous release working ([below](#compatibility-across-one-release)).

### Compatibility across one release

doorstep upgrades itself with a rolling update, and the way back is reverting its pin ([self-hosting.md](self-hosting.md)), so the previous release must run against the new schema ([ADR 0023](decisions/0023-one-release-schema-compatibility.md)). Migrations follow expand/contract:

- **Expand** (release N): add tables, nullable columns, columns with defaults, indexes, enumeration values. Write both old and new shapes while old readers exist.
- **Contract** (release N+1 or later): drop, rename, change types, add `NOT NULL`, remove enumeration values, only once nothing deployed reads the old shape.

For the project's own install every merge to `main` is a release ([ADR 0022](decisions/0022-self-hosting-follows-main.md)), so a contract migration merges only after its expand has been deployed. Name it `NNNNN_contract_<description>.sql` and raise the floor in the same file to the newest migration of the version deployed before it:

```sql
UPDATE schema_compatibility SET min_binary_schema = 14;
```

Find that version with `git ls-tree --name-only <deployed commit> internal/store/migrations/ | tail -1`, where the deployed commit is the newest succeeded deployment's (`doorstep deployments doorstep`). The supported downgrade is exactly one release; the floor is a lower bound, not a counter.

`TestEmbeddedMigrationsFollowCompatibilityPolicy` enforces the mechanical part for migrations after `00011`: a file containing any of the following must be a contract file, a contract file must raise the floor, and the floor must be at least `12`, never decrease, and stay below the file's own version.

| Flagged | Examples |
| --- | --- |
| any `DROP` of an object | `DROP TABLE`, `DROP COLUMN`, `DROP TYPE`, `DROP VIEW`, `DROP INDEX`, `DROP TRIGGER`, `DROP FUNCTION`, ... |
| dropping column properties | `ALTER ... DROP DEFAULT`, `ALTER ... DROP IDENTITY` |
| `DROP CONSTRAINT` | unless the same file re-adds a `CHECK` with that name |
| renames and type changes | `RENAME`, `ALTER COLUMN ... TYPE`, `SET DATA TYPE` |
| new restrictions | `SET NOT NULL`, `ADD COLUMN ... NOT NULL` without a default, `ADD ... UNIQUE`, `PRIMARY KEY`, `FOREIGN KEY`, `EXCLUDE` |
| deleting data | `TRUNCATE` |

Not flagged: `DROP NOT NULL`, `DROP EXPRESSION`, constraints inside `CREATE TABLE`, and replacing a `CHECK` under the same name (how enumeration values are added).

Review what the test cannot see:

- **Enumerations.** The previous release must not crash on a new value; removing a value is a contract step.
- **Values old readers cannot parse**: new `jsonb` shapes, text formats or meanings.
- **Indexes behind `ON CONFLICT`**: changing a unique index the previous release relies on, or adding a `CREATE UNIQUE INDEX` on an existing table, can break its writes.
- **`NOT NULL` and defaults**: new required columns need defaults the old inserts can rely on.
- **Backfills**: large `UPDATE`s hold locks while the old pod serves; batch them or defer them.
- **The trailer.** A pull request that changes `internal/store/migrations` needs a `Doorstep-Migration: true` line in a commit message, so the self-hosted install flags the release ([self-hosting.md](self-hosting.md#configuration)). The `migration-trailer` CI job enforces it.

## Schema

Ids are `bigint GENERATED ALWAYS AS IDENTITY`; timestamps are `timestamptz`. `queue_entries`, `deployment_events` and `locks` carry `app_id` with a composite foreign key to `deployments (id, app_id)`, so the copy never disagrees. A trigger maintains `updated_at`.

| Table | Holds |
| --- | --- |
| `apps` | one row per target (`name`, `environment`); never deleted, so history survives removing an app from configuration |
| `deployments` | one row per deployment or rollback (below) |
| `queue_entries` | the claim table (below) |
| `locks` | freeze locks and deployment locks; a null `app_id` is the global freeze; released and expired rows are deleted ([locks.md](locks.md)) |
| `lock_events` | append-only freeze history (below) |
| `deployment_events` | append-only deployment history: `transition`, `gate`, `lock` and `note` events |
| `gate_results`, `gate_reports` | latest gate results, and reports posted for `external` gates (below) |
| `tracked_commits` | commits intake is watching CI for (below) |
| `blocks` | blocked versions (below) |
| `api_tokens` | token name, SHA-256 hash, role, creator, expiry, last use, revocation; revoked rows are kept so names are never reused |
| `auth_sessions` | session token hash, identity snapshot, role, expiry; deleting a row signs the session out |
| `auth_logins` | sign-ins in progress (state hash, nonce, PKCE verifier, return path), 10 minutes, single use |
| `audit_log` | who asked for what ([authentication.md](authentication.md#audit-log)); append-only by trigger, no foreign keys |
| `webhook_deliveries` | claimed GitHub `push` deliveries (below) |
| `intake_poll_state` | the poll lease (below) |
| `schema_compatibility` | the compatibility floor (below) |

### `deployments`

| Column | Notes |
| --- | --- |
| `app_id` | the target |
| `kind` | `deploy` or `rollback` |
| `state` | see [architecture.md](architecture.md#state-machine-and-concurrency) |
| `source`, `requested_by` | `webhook`, `poll`, `api`, `cli` or `system`; the actor string |
| `source_repository`, `commit_sha` | app commit (40 lowercase hex) |
| `image_repository`, `image_tag` | requested image (tag = full commit SHA by convention) |
| `image_digest` | resolved digest, null until resolved |
| `previous_digest` | digest observed in git before pinning; git stays authoritative |
| `pin_commit_sha`, `gitops_repository` | the pin commit and its repository |
| `argocd_revision` | revision Argo CD reported; free text |
| `parent_id`, `rollback_of_id`, `superseded_by_id` | lineage: retry of, rollback of, superseded by |
| `failure_reason` | why it failed |
| `migration`, `migration_reason` | flagged as containing database migrations, and why (200 characters max); set at creation, never changed |
| `created_at`, `updated_at`, `started_at`, `finished_at` | `started_at` on first active state, `finished_at` on terminal |

The partial unique index `deployments_one_active_per_app` allows at most one deployment per target in `resolving`, `pinning`, `syncing` or `verifying`, whatever the queue does.

### `queue_entries`

A row exists from enqueue until the deployment needs no more work; a terminal transition deletes it in the same transaction.

| Column | Notes |
| --- | --- |
| `deployment_id` | primary key |
| `app_id` | the target |
| `priority` | `normal` 0, `urgent` 100, `rollback` 200; higher runs first |
| `enqueued_at`, `available_at` | a future `available_at` delays the entry (backoff) |
| `lease_owner`, `lease_expires_at` | both null or both set |
| `attempts` | incremented on every claim |

Triggers run `pg_notify('doorstep_queue', <schema>)` on insert, delete, lease release and priority or availability changes ([Wake-ups](#wake-ups)).

### `lock_events`

Append-only freeze history: `app_id` (null for global), `action` (`locked`, `unlocked`, `expired`, `reminded`), lock `owner`, `actor` (who unlocked; empty for system actions), `reason`, `expires_at`, `occurred_at`. Written with each lock change. Kept indefinitely. Who asked, with their role, is also in `audit_log`, except for expiry and reminders.

### `gate_results`

The latest result per deployment and gate name (`UNIQUE (deployment_id, name)`): `type`, `phase` (`before`/`after`), `status` (`pending`, `passed`, `failed`, `skipped`), `message` (up to 1024 bytes), `evidence` (`jsonb`), `started_at`, `finished_at`. Only the gate evaluator writes it ([gates.md](gates.md)).

- `started_at` resets when a result goes from a verdict back to `pending`, so a gate timeout restarts. Timeouts compare `updated_at` with `started_at`, both on the database clock.
- Every status change also appends a `gate` event.
- A final status that contradicts a final `gate_reports` verdict is refused, so a timeout computed before a report arrived cannot overrule it.

### `gate_reports`

Reports posted for `external` gates ([api.md](api.md#external-gate-results)), one per deployment and gate: `status` (`pending`, `passed`, `failed`), `message`, `url`, `details` (up to 32 KiB), `reported_by`. A `pending` report may be replaced; a final one may not. A report and a gate result for the same gate are serialised on the `gate_results` row, so they cannot both decide it.

### `tracked_commits`

One row per app and pushed commit that intake watches CI for ([architecture.md](architecture.md#merge-and-ci-detection)); per app because apps sharing a repository can require different checks. Columns: `repository`, `branch`, `commit_sha`, `source`, `pushed_by`, `checks_state` (`pending`, `success`, `failure`), `checks` (evidence), `deployment_id`, `enqueued_at`, `superseded_by_id`, `evaluated_at` (when the checks were read from GitHub).

A commit is open while `enqueued_at`, `superseded_by_id` and `skipped_at` are null; only open commits are evaluated. `enqueued_at` is kept even if the deployment is later deleted, so a commit never deploys twice. `skipped_at` and `skip_reason` (migration 00013) are set together when intake skips a commit that changes nothing deployable; nothing ties them to `enqueued_at`, because the previous release may still enqueue a skipped commit during a rollout. Tracking and settlement both lock the app's `apps` row first, so pushes and settlements for one app are serialised and the branch head always wins.

### `blocks`

One row per blocked version ([rollback.md](rollback.md#blocks), [ADR 0009](decisions/0009-blocks-in-postgres-mirrored-to-git.md)): `digest` and/or `commit_sha` (at least one), `reason`, `created_by`, the rolled-back `deployment_id` and `rollback_id` when a rollback created it, `block_commit_sha` (the pin commit carrying its `Doorstep-Block` trailer, null until mirrored), `cleared_at`/`cleared_by`, and `unblock_commit_sha`. A block is active while `cleared_at` is null; cleared rows stay as history. There is at most one active block per app and digest, and per app and commit; blocking again extends the existing block.

### `webhook_deliveries`

GitHub `push` deliveries doorstep has claimed ([github-app.md](github-app.md#webhooks)): `delivery_id` (`X-GitHub-Delivery`), `event`, `claimed_at`, `completed_at`. A completed ID is answered as a duplicate; a failed delivery deletes its row so a manual redelivery runs; a claim older than the handler timeout plus ten seconds is taken over. `serve` deletes rows older than seven days hourly while the webhook route is mounted (GitHub allows redelivery for about three days). The table only saves GitHub calls: tracking is exactly-once on its own.

### `intake_poll_state`

A single row whose `next_poll_at` is when the next poll cycle may start. A replica claims a cycle by moving `next_poll_at` forward by a lease, without holding a lock across GitHub calls, and on completion sets it to one interval after the cycle ended. A replica that dies mid-cycle delays polling until its lease expires.

### `schema_compatibility`

A single row holding `min_binary_schema`, the oldest newest-migration a binary may embed and still start against this database. Migration `00012` sets it to `12`; contract migrations raise it. It is read only when the database is ahead of the binary.

## Transactions

`Store.InTx(ctx, func(tx *store.Store) error)` runs the callback in a `READ COMMITTED` transaction with a store bound to it; nested calls create savepoints. It commits on `nil` and rolls back on an error or panic. Nothing retries automatically.

## Transitions and lineage

`Store.TransitionDeployment` is the only way a deployment changes state after creation:

1. It validates the move against the state machine (`core.ErrInvalidTransition`). A move to `failed` needs a `FailureReason`, to `superseded` a `SupersededByID`.
2. It updates `WHERE id = $1 AND state = $from`. A lost race is `core.ErrStateConflict`; a missing deployment `core.ErrNotFound`.
3. It appends a `transition` event, and on a terminal state deletes the queue entry, in the same transaction.

It sets `started_at` the first time the deployment becomes active and `finished_at` on a terminal state. Because nested `InTx` is a savepoint, failing a deployment and queuing its rollback commit together ([ADR 0002](decisions/0002-rollback-is-a-new-deployment.md)).

Lineage (digest, previous digest, GitOps repository, pin commit, Argo CD revision) is a patch, written with a transition or alone through `SetLineage` (which adds a `note` event). Each value is also recorded in the event's `data`. The last write wins until the deployment is terminal; then lineage is final.

Transitions do not check the queue lease; the compare-and-set is the guard.

## History read models

These back the [API](api.md), the UI and rollbacks:

- `ListDeployments`: filtered, newest first, keyset-paginated on id; limit default 50, max 200.
- `GetDeploymentHistory`: a deployment with its newest 500 events, gate results, rollbacks and retries, read in one `REPEATABLE READ` snapshot.
- `LastSuccessfulDeployment`: the rollback target. The `succeeded` deployment that finished last (by `finished_at`, not id, because a high-priority rollback can finish before an older deploy) with a digest, skipping a given digest and any blocked digest. A succeeded rollback counts.
- `CurrentDeployment`: the version a rollback replaces. The newest deployment that is active, succeeded, or failed or cancelled after pinning.
- `MigrationsBetween`, `UnreleasedMigrations`, `LastDeployCommit`: migration-flag lookups for rollbacks and intake ([rollback.md](rollback.md#migration-aware-releases)).
- `TimeInState`: time since the deployment last entered a state, on the database clock; the engine uses it for deadlines, so a `syncing → syncing` retry restarts the sync deadline.
- `Diagnoses`: earlier diagnoses of this deployment and of other digests on the same target within 7 days, which the retry policy uses to tell a bad node from a bad release.

## Claiming work

`Store.Claim` leases the next deployment in one statement (`FOR NO KEY UPDATE ... SKIP LOCKED`). An entry is eligible when:

- its deployment is `queued` or active;
- `available_at <= now()`;
- it has no live lease, and no other entry of the same app has one (its worker may still be finishing a step);
- it is the head of its target, ranked by (active first, priority, oldest). An in-flight deployment always outranks queued entries of its app, even after its lease expired;
- it is not frozen: it is active, a rollback, or no live freeze covers its app ([locks.md](locks.md#what-a-freeze-blocks)). A frozen head holds everything behind it, except a higher-priority rollback, which becomes the head.

Eligible entries are taken in rank order, so resumed in-flight work goes before new work. A claim sets the lease to `now() + lease` and increments `attempts`. An expired lease makes the entry claimable again, so a crashed replica never wedges a target.

After claiming, a second statement re-checks for a live lease or a newly committed freeze on the target; if found, the claim is rolled back and retried without that target. Freezes and claims are strictly ordered: an app freeze takes the same `apps` row lock, and a global freeze takes an advisory lock that every claim takes shared. The unique index on active deployments is the final guard.

### Batching

`Store.ClaimBatch` (used by `queue.Queue`) adds batching when the claimed head is a queued `deploy`. Among the first `limit` queued deploys of the app at the head's priority, the one with the newest commit wins, where a commit's age is when it was first enqueued. The others, plus lower-priority queued deploys older than the winner, become `superseded` unless their commit is newer than the winner's. If the winner is not the head, the winner is leased instead. Rollbacks and in-flight heads never batch. See [queue.md](queue.md#batching) and [ADR 0003](decisions/0003-queue-batching-and-urgent.md).

### Enqueue and leases

- `EnqueueDeployment` locks the app row; for a `deploy` of a commit already queued or in flight it returns that deployment (`created = false`) and raises its priority if needed.
- `HeartbeatQueueEntry` extends a live lease the worker owns. `ReleaseQueueEntry` clears the lease and sets a delay, or deletes the entry if the deployment is terminal. `CompleteQueueEntry` deletes it. Each returns `core.ErrLeaseLost` if the worker no longer holds the lease.

### Wake-ups

`Store.ListenQueue` holds one dedicated connection outside the pool, runs `LISTEN doorstep_queue`, and wakes workers for notifications from its own schema, reconnecting with backoff from 1 to 30 s. Workers also poll, so notifications only cut latency, and poolers that drop `LISTEN` still work.

## Clock

Row timestamps, leases, lock expiry and reminders, webhook retention, the poll claim and all eligibility checks use the database's `now()`, the only clock all replicas share. This is the one exception to the injected-clock rule ([architecture.md](architecture.md#dependency-rules)); the engine passes lease lengths as durations. Tests expire a lease by updating `lease_expires_at` directly.

## Testing

Integration tests use `internal/store/storetest`, which gives each test its own schema; see [development.md](development.md#integration-tests).
