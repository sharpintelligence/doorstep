# 0002: A rollback is a new deployment

- Status: Accepted
- Date: 2026-12-05

## Context

[ADR 0001](0001-go-and-core-design.md), decision 5, makes a rollback a forward commit that travels the same queue, lock and gate path as a deploy. The first architecture draft instead modelled rollback as states of the failing deployment (`failed → rolling_back → rolled_back | rollback_failed`). The two lead to different schemas, queue rules and engine code, so the choice had to be made before the deployment state list was fixed in migration 00001.

## Decision

A rollback is its own deployment row, not a phase of the deployment it reverts.

- It has `kind = rollback`, `rollback_of_id` pointing at the reverted deployment, and the previous digest as its image, or for a promoted app the target's promoted `main` commit ([ADR 0025](0025-promoted-apps-deploy-through-forward-only-branches.md)). It is queued at a higher priority than deploys, so it is next for its target.
- It moves through the deploy states: `queued → resolving → pinning → syncing → verifying → succeeded`, or `failed`/`cancelled`. The engine skips the CI and soak gates for it but still waits for synced and healthy.
- The reverted deployment ends in an ordinary terminal state. A deploy whose gates fail after pinning ends `failed`; the engine fails it, deletes its queue entry and enqueues the rollback in one transaction. A deploy still in flight when an operator rolls back is `cancelled`, and the rollback takes over its lock.
- There are no `rolling_back`, `rolled_back` or `rollback_failed` states; terminal states have no outgoing transitions. "Was this rolled back, and did it work" is a read: the latest deployment whose `rollback_of_id` names it, and its state.
- A failed rollback is not rolled back automatically. The engine records it and notifies; an operator decides.

## Options considered

### A new deployment (chosen)

One state machine, queue path and gate set for deploys and rollbacks, as ADR 0001 asks. Queue priority already expresses "rollback goes first". History shows the rollback as its own row with its own events, gates, pin commit and timestamps. Cost: the link is a foreign key, so read models join on `rollback_of_id`.

### Rollback states on the failing deployment

Keeps deploy and rollback in one record, but needs a second copy of the pin, sync and verify steps, puts two pin commits, digests and gate sets on one row, stops `failed` being terminal, and has no row to use when rolling back an in-flight deploy or an older succeeded one.

## Consequences

- `core.State` and the `deployments` check list the states `queued`, `resolving`, `pinning`, `syncing`, `verifying`, `succeeded`, `failed`, `cancelled` and `superseded`, plus `skipped` ([ADR 0024](0024-skip-commits-that-change-nothing-deployable.md)) and `staging` ([ADR 0027](0027-ephemeral-staging-before-the-prod-pin.md)). Active states are `resolving`, `staging`, `pinning`, `syncing` and `verifying`. Rollbacks never stage, so they keep the path above.
- The queue claims only deployments that are `queued` or active, so an entry left by a terminal deployment is never handed out.
- UI, API and notifications show a rollback as a `rollback` deployment linked to the one it reverts.
- Retrying a rollback is a new rollback deployment with `parent_id` set, like any retry.
