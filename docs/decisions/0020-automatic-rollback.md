# 0020: Automatic rollback

- Status: Accepted
- Date: 2026-12-10

## Context

[ADR 0017](0017-retry-before-rollback.md) gives a failed deploy's `failed` event a durable verdict, `decision` and `rollback_eligible`, so automatic rollback can act without parsing text. Operators of small clusters want a deploy that fails its after gates, or whose sync keeps failing because of the version, put back on the last good digest without waking anyone, while a release with migrations must never be rolled back unattended ([ADR 0015](0015-migration-aware-releases.md)). The engine imports only `core` and the standard library and owns the failed event's schema; the rollback decision needs the app's row lock and `rollback.Repository`.

## Decision

1. Automatic rollback is opt-in per app with `auto_rollback: true`, off by default, with no other knobs.
2. It triggers on exactly the failures whose event has `rollback_eligible: true`: a deploy that failed in `syncing` or `verifying` with a pin, with decision `version_caused` or `retries_exhausted`, or an after-gate failure of class `version`. A promotion commit counts as a pin. For a promoted app synced by a check run, a failed apply run is version-caused and a sync deadline without a completed apply run is not eligible ([ADR 0028](0028-promoted-compose-stacks-converge-from-their-deploy-branch.md)), so a CI outage does not trigger rollbacks that would need CI too. Rollbacks are never eligible, which is the loop guard.
3. The decision lives in the engine, not the failure policy. `retry.Policy` stays pure judgement; there is no new `FailureAction`. In `failFinal`, an eligible failure of an app the optional `AutoRollbacker` port reports as enabled goes to `FailAndRollBack` instead of a plain transition.
4. Failing the deploy, queuing the rollback, cancelling queued deploys of the blocked commit, creating the block and auditing are one transaction. `(*rollback.Service).Automatic` runs it under the app's row lock and calls back into the engine (`Fail func(RollbackPlan) (Transition, error)`) to build the failed transition once the outcome and rollback id are known, so the event schema stays in `engine` and the locked decision in `rollback`. A compare-and-set failure on the deploy undoes everything.
5. The target is `LastSuccessfulDeployment` (newest succeeded, unblocked, with a digest; for a promoted app, the newest succeeded promotion whose `main` commit is not blocked, [ADR 0026](0026-promoted-app-versions-and-blocks.md); image deployments are never a promoted app's target). Outcomes when nothing is rolled back: `no_target` (no target); `same_version` (target digest equals the failing digest, and with `gitops.pin_source_ref` also its commit, or for a promoted app the target's version equals the failing version, so the premise that the new version caused the failure is false; nothing is blocked); `rollback_in_progress` (a rollback is already queued or running). Unlike a manual rollback, which skips the current version to reach the previous distinct one, the automatic path passes no exclusion, so it never blocks the last version known to work without a person deciding.
6. When `MigrationsBetween(target, to, failing)` returns anything, nothing is queued or blocked (`withheld_migrations`), and the failure reason keeps the original cause first and ends with `; automatic rollback withheld: release flagged as not safely reversible; roll back with --confirm-migration-rollback`.
7. A newer queued deploy does not suppress the rollback; it runs afterwards, as after a manual rollback.
8. No new notification kind, audit action or metric. `deploy.failed` carries the outcome in its message, followed by `deploy.queued` for the rollback; the audit row is `rollback.request` by `system:doorstep` with `"automatic": true` and `"trigger"`; `doorstep_rollbacks_total` counts `gate_failed` and `sync_failed`, from `rollback.Service` like manual rollbacks.
9. The failed event gains an optional `auto_rollback` object (`outcome`, `rollback_id`, `to_deployment_id`, `digest`, `migration_deployment_ids`). No store migration.

## Options considered

- **A failure policy action** (`FailureActionRollBack` from `retry.Policy`). Rejected: the policy would need the app's setting, mixing configuration with classification, and the engine would re-validate eligibility anyway.
- **Two steps: fail, then enqueue.** Rejected: a crash between them leaves a failed deploy with no rollback, or a rollback beside a still-running deploy, and an eligible failure silently not acted on.
- **A rollback port owned by the engine with its own store code.** Rejected: `rollback.Repository` already has every method needed (`LockTarget`, `LastSuccessfulDeployment`, `MigrationsBetween`, `EnqueueDeployment`, `TransitionDeployment`, `CreateBlock`, `RecordAudit`), and reusing the manual path's lock order (app row, then deployments) rules out deadlocks between them.
- **Skipping to an older, different digest when the last success has the failing digest**, as a manual rollback does. Rejected for the unattended path: it would block the last known good version without a person deciding.
- **A list of triggers** (`auto_rollback: [gate_failed]`). Rejected: a sync failure is eligible only when the version was judged the cause or the budget is spent, the same evidence a failed gate gives; one boolean is simpler.
- **Holding the rollback when a newer deploy is queued.** Rejected: that deploy may wait behind `before` gates for hours while a version that failed its gates stays live.
- **A `deploy.rollback_started` notification kind.** Rejected: touches core kinds, configuration validation, every formatter and the UI, and the existing sequence says the same.

## Consequences

- One rule covers both rollback paths: the same block, cancellation, audit shape and queue priority.
- The engine port is small and its fake trivial: it calls `Fail` with a scripted plan.
- A deploy whose rollback was withheld, had no target or was the same version stays failed and pinned until a person acts; the notification says why.
- A transient database error during the transaction returns the step's error; the runner retries the claim and reaches the same decision, so no partial state appears.
- A compare-and-set conflict on the failing deploy is final (someone else moved it); a conflict while cancelling a queued duplicate is retried like the manual path.
- A request the rollback service rejects (`core.ErrInvalidRollback`, a programming error) is logged and the deploy fails without an automatic rollback rather than being re-run forever. It is the only case where an eligible failure of an opted-in app has no `auto_rollback` outcome.
- A rollback is a git write that a working Argo CD must apply, so a broken upgrade of Argo CD's own Application can fail its rollback too ([ADR 0025](0025-promoted-apps-deploy-through-forward-only-branches.md)).
