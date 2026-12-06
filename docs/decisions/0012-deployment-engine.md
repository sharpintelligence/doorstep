# 0012: The deployment engine

- Status: Accepted
- Date: 2026-12-05

## Context

The adapters a deployment needs (queue and runner, registry, pin writer, Argo CD watcher, gates, blocks, notifications, metrics) need something to drive a deployment from `queued` to a final state across several replicas, survive restarts at any point, never wedge a target (one active deployment per target), keep rollbacks and urgent deploys moving, and leave room for retries and automatic rollback. The claim puts in-flight deployments ahead of everything else for a target, and a `schedule` or `lock` gate can hold a deploy for days.

## Decision

1. **Before gates hold the deployment in `queued`.** The engine evaluates the `before` phase on a claimed, untransitioned deployment. Pending releases the entry with a 30 second delay; passed moves `queued → resolving`, which is when the deployment starts; failed moves `queued → failed`.
2. **One handler run per claim, idempotent steps.** `Engine.Handle` loops through admit, resolve, stage (for image apps with staging, [ADR 0027](0027-ephemeral-staging-before-the-prod-pin.md)), pin, sync and verify within one claim until the deployment is terminal, a step asks for a delayed release, or an error or cancellation stops it. Each step re-derives its work from the persisted deployment, so a re-claim resumes at the current state.
3. **Engine-owned port types, adapters in the composition root.** `engine` imports only `core` and the standard library. It declares `Claim`, `Result`, `Transition`, `PinRequest`, `PinResult` and `Outcome` and the ports `DeploymentStore`, `DigestResolver`, `PinWriter`, `SyncWatcher`, `GateEvaluator`, `BlockList`, `AutoRollbacker`, `Notifier`, `Metrics` and `FailurePolicy`, plus a staging port that commits and deletes a run's staging parameter file and lists the live ones (ADR 0027), adapted from `gitops`. `internal/cli` adapts `store`, `registry`, `gitops`, `queue`, `metrics` and automatic rollback (over `rollback.Service`); `*argocd.Watcher`, `*gates.Evaluator`, `*rollback.Service` and `*notify.Dispatcher` satisfy their ports directly. There is no queue or locker port. The resolving step's ports are digest-shaped; for a promoted app, which has no image, `resolving` reads the candidate `main` commit's tree and checks content blocks instead, and `pinning` writes a promotion commit to `deploy/<app>` ([ADR 0025](0025-promoted-apps-deploy-through-forward-only-branches.md), [ADR 0026](0026-promoted-app-versions-and-blocks.md)). With staging enabled, a promoted app's deployments go `resolving → staging → pinning`, and the staging candidate is the merged `main` commit ([ADR 0027](0027-ephemeral-staging-before-the-prod-pin.md)).
4. **Explicit error classification and per-state deadlines.** Adapters wrap errors in `engine.ErrPermanent` (fail now), `engine.ErrNeedsAttention` (fail now and leave the pull request, or a promoted app's foreign `deploy/<app>` head, for a person) or `engine.ErrImageNotReady` (retry every 15 s); Argo CD outcomes use the `core.ErrSync*` sentinels; everything else, including a pull request not merged yet, is transient and the runner backs off. A state conflict or cancelled context stops the handler without failing anything. Retries are bounded by time in state, computed in Postgres from the event log (`store.TimeInState`): resolving 15 minutes, staging the app's `staging.timeout` until its staging gates pass, pinning 45 minutes, syncing the app's sync timeout, and a rollback's pin confirmation in verifying 1 hour. Long calls get the remaining time as a context deadline with a 10 second floor: `Pin` while pinning, and the watcher while syncing or waiting for a rollback's re-pin.
5. **One failure choke point.** Every failure goes through one method that asks the `FailurePolicy` (stage, class, reason, sync failure, gate outcome) before `→ failed`. The policy's actions are `fail` and `retry` ([ADR 0017](0017-retry-before-rollback.md)); automatic rollback hangs off the same point ([ADR 0020](0020-automatic-rollback.md)).
6. **Post-commit announcements.** The worker emits each `deploy.*` event after its own successful transition. `deploy.queued` and `deploy.cancelled`, whose transactions run outside the engine, are announced by `Engine.Queued` and `Engine.Cancelled` from decorators in `cli` around intake settlement, rollback and deploy requests, after those transactions commit. `Cancelled` also abandons the pull request of a cancelled deployment that had started, and deletes the staging parameter file of a cancelled deployment that was in `staging`.

## Options considered

- **Before gates in `resolving`.** Simpler state table, but a deployment waiting for a window would be in flight and block rollbacks, urgent deploys and batching for its target while the window is closed. Rejected.
- **`queued → resolving → failed` for a failed before gate.** No new transition, but records a start that never happened (`started_at`, `deploy.started`, the started counter). Rejected for `queued → failed`.
- **One step per claim.** Equally correct but costs four extra release and claim round trips per deployment and wake-up latency between steps. Rejected.
- **Moving `store.Transition`, `queue.Claimed` and `gitops.Request` into `core`.** Avoids adapters but puts adapter-shaped types in the domain package. Rejected for thin adapters.
- **Retries inside each adapter.** Each adapter would invent a policy without knowing the deployment's age. The engine owns retry policy.
- **Emitting `deploy.queued` inside the enqueue transaction.** Could announce a deployment that then rolls back. Rejected; a post-commit announcement may arrive after `deploy.started`, acceptable for best-effort notifications ([ADR 0006](0006-notifications-are-best-effort.md)).
- **Configuration keys for intervals and deadlines.** Not needed; they are constants with `engine.Options` overrides for tests. The number of claims a replica works on at once is configurable (`engine.concurrency`), because a claim is held through a whole sync and the right number depends on how many apps deploy together.
- **Confirming a rollback with a read of the pinned digest.** Cheaper than calling `Pin` again, but after an interrupted re-pin the digest reads as current while the new pin commit was never synced or gated, and gate verdicts are sticky. Calling `Pin` with `Repin` returns the rollback's newest pin commit, so the engine notices an unrecorded commit and confirms it before succeeding.

## Consequences

- A deployment held by a before gate shows as `queued` with its gate results, not in flight, and the newest commit wins when a window opens.
- A dependency outage cannot wedge a target: past its deadline the deployment fails with the last error and the queue moves on.
- A crash between a transition and its notification loses the notification; history is the durable record.
- A failed deploy that already pinned stays pinned until an operator or, for apps that opt in, automatic rollback rolls it back.
- `serve` refuses to start with apps configured but without the GitHub App or a Kubernetes connection, except in staged mode (ADR 0027, decision 11), which opens neither.
