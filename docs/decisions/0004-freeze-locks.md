# 0004: Freeze locks stop new deploys, not recovery

- Status: Accepted
- Date: 2026-12-05

## Context

Operators need to stop deploys for a while (a migration, an incident, a holiday freeze) for one app or for everything. A lock has an owner, a reason and an optional expiry, and locked apps keep queueing but do not deploy.

"Do not deploy" needs a precise boundary: a deployment passes through `resolving`, `pinning`, `syncing` and `verifying`, with `staging` between `resolving` and `pinning` for apps that stage ([ADR 0027](0027-ephemeral-staging-before-the-prod-pin.md)), and a rollback is its own higher-priority deployment ([ADR 0002](0002-rollback-is-a-new-deployment.md)). A freeze also needs a global form, an expiry that works across replicas, and an audit trail that outlives the lock row. The `locks` table from migration 00001 had `owner`, `reason`, `expires_at` and `UNIQUE (app_id, kind)`, with `app_id` required.

## Decision

- A live freeze stops only the **start** of an ordinary deploy: the claim skips a `queued` deployment of kind `deploy` while an app freeze or the global freeze covers its app. Active deployments stay claimable and finish, except that a deployment in `staging` is held at `staging → pinning` by its `staging-lock` gate while a freeze covers its app ([ADR 0027](0027-ephemeral-staging-before-the-prod-pin.md), decision 13). Rollbacks are never blocked. Intake is untouched, so locked apps keep queueing.
- The freeze is one more condition in the claim statement, and the post-claim re-check (fresh snapshot under the app row lock) rejects a claim that a just-committed freeze covers. An app freeze locks the app row first, so it and a claim of that app are strictly ordered. A global freeze takes an exclusive transaction-level advisory lock that every claim takes in shared mode, so it waits for claims in progress and new claims wait for it, without claims serialising against each other. Once a lock request succeeds, no deploy it covers starts. The `staging → pinning` transition takes the same app row lock and shared advisory lock and re-reads live locks in its transaction, so once a lock request succeeds no deployment it covers moves from `staging` to `pinning` either.
- A global freeze is a `locks` row with a null `app_id` and kind `freeze`. A partial unique index allows one; a check constraint keeps deployment locks per app. No sentinel app row.
- Expiry uses the database clock everywhere. An expired row counts as absent at once and is deleted lazily, with an `expired` notification, by the next lock of its scope or a once-a-minute sweep.
- Locking a held scope is a conflict that returns the holder; nothing is overwritten. Any deployer may unlock any freeze, recorded with their identity. The owner is always the authenticated caller.
- Reminders for long-held locks are claimed with `UPDATE ... SET reminded_at = now() ... RETURNING`, so one replica sends each without leader election.
- Every lock, unlock, expiry and reminder is written to an append-only `lock_events` table in the same transaction.

## Options considered

### Block the start of ordinary deploys only (chosen)

A freeze is for keeping production as it is. A half-finished deployment completes, because stopping it between pinning and syncing would leave git and the cluster mid-change and its lease would be re-claimed forever. A deployment in `staging` has pinned nothing, so it is held before its pin instead, and pins once the freeze lifts. Rollbacks keep their priority, so a bad version can be reverted during a freeze. Shipit and GitHub's deploy locks behave the same. Cost: "frozen" does not mean "nothing changes"; an operator who wants nothing to move must also wait for the in-flight deployment, which the lock API and `doorstep locks` do not show (history and the web UI do).

### Block every claim of a locked app

Strands in-flight deployments mid-step and blocks rollbacks, so a freeze taken during an incident prolongs it.

### Block rollbacks too, with an override

A second lock kind or force flag for a case almost never wanted, and the safety path then depends on remembering the override.

### Global lock as a sentinel app row, or a separate table

A sentinel app leaks into listings, history and metrics; a separate table duplicates columns and gives the claim two places to look. A nullable `app_id` with a partial unique index is the smallest change.

## Consequences

- Migration 00003 makes `locks.app_id` nullable and adds `reminded_at`, `locks_global_check`, `locks_expires_at_check`, `locks_global_kind_key` and the `lock_events` table.
- Expiry is correct without the sweep; the sweep only cleans up and notifies.
- The engine does not enforce freezes on the start of a deploy; the claim does. The hold at `staging → pinning` is the staging-phase `staging-lock` gate (ADR 0027), recorded like any gate, with the transition re-reading live locks under the claim's locks; the `lock` gate reads `locks.Service.Blocking` to show why a deploy is waiting ([ADR 0011](0011-built-in-gates-and-deploy-schedules.md)).
- A reminder can be lost if a replica dies between marking and sending it; the next follows one interval later.
- The `deployment` lock kind is allowed by the schema, but nothing takes one.
