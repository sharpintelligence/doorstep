# 0015: Migration-aware releases

- Status: Accepted
- Date: 2026-12-04

## Context

A rollback re-pins an earlier image ([ADR 0002](0002-rollback-is-a-new-deployment.md)). If the release being rolled back ran database migrations, the earlier image meets a schema it was not written for. Rolling back is often still right (the migration was additive, the code is the problem), but a person must decide knowingly, and automatic rollback must not decide for them. Operators also want a fresh backup right before such a release goes out.

Signals that depend on someone remembering are fragile: a commit trailer lives in the squash message, which can be edited away at merge time, a label can be forgotten, and a CI check that asks for them is advisory unless the branch requires it. A missed flag means an automatic rollback across a migration and no backup. The files a release changes say whether it adds a migration without anyone having to remember.

Constraints: doorstep never writes to the cluster; git is the source of truth for what is pinned; intake drops stale pushes and supersedes commits that never went green, so a release can contain merges that never had their own deployment; the evaluator calls every pending gate of a phase on every pass with a 30 second cap per call; `gates` may not import `notify`.

## Decision

- **The flag describes the whole release.** When a commit's checks turn green, intake inspects the range between the app's previously enqueued deploy commit (its newest `deploy` row) and the new head. With `migrations.paths`, a GitHub compare reads the files the range changes, and the release is flagged when any changed path, or the old path of a rename, matches a pattern. With the trailer or labels, the same compare call also reads the commits (at most 50) and, when labels are configured, one `commits/{sha}/pulls` call is made per commit; without a usable base for that compare (no earlier deploy; compare `behind`, `identical` or `404`) only the head commit is inspected, and a range over 50 commits is flagged conservatively. Because that base may never have reached the cluster (batched away, or failed before its pin), intake also carries forward the flag of every flagged `deploy` row newer than the last one that reached the cluster and not released itself (`Store.UnreleasedMigrations`).
- **Recognition is opt-in per app** (`apps[].migrations`): path patterns (`paths`, the same glob syntax as `source.ignore_paths`), pull request labels, counted only on merged pull requests into the app's branch, and a `Doorstep-Migration: true|yes` commit trailer, on by default when the block exists. Any one of them flags the release; paths are the automatic signal and the trailer and labels are extra ones. Without the block nothing is detected and no extra API calls are made.
- **Detection fails closed.** It runs in intake's settle step, outside the Postgres transaction, only for a `success` evaluation. When the changed files can never be known, the release is flagged: the comparison names a commit GitHub does not have or an invalid SHA, its file list is truncated (300 files or more), or there is no earlier deploy from the same repository to compare with. A head that is `behind` or `identical` to the base changes nothing, as does a head that is the base itself. On any other GitHub error (a server error, a rate limit, a timeout, the network), whether reading files, commits or pull requests, the commit is neither settled nor enqueued, and the next check event or poll retries; nothing deploys meanwhile.
- **The flag lives on the deployment** (`deployments.migration`, `migration_reason`), not on tracked commits. Superseded deployments keep their rows and the release that superseded them carries their flag.
- **Crossing is pure SQL.** A rollback from `current` to `to` crosses the target's flagged `deploy` rows created after `to`'s commit was first enqueued, not of `to`'s commit, and no newer than `current` (`Store.MigrationsBetween`). Rolling back to a flagged release, or forward, crosses nothing.
- **Confirmation.** A crossing rollback without `confirm_migration_rollback` (CLI `--confirm-migration-rollback`) answers `409 migration_confirmation_required` and writes nothing. `deployer` suffices. A confirmed rollback is itself flagged and audits the crossed deployments.
- **Automatic rollbacks across a flagged release are withheld**: the deploy fails with a reason telling the operator how to roll back by hand, and notifies.
- **The backup is a webhook gate.** A `before` gate of type `backup` POSTs a signed JSON request to an operator endpoint and polls by re-POSTing it with an `Idempotency-Key` that is stable for one request (it includes `requested_at`, so an explicit re-run gets a fresh key) until the receiver reports success. A signing secret is required. It runs for flagged releases by default, for rollbacks only on request, and is *deferred*: the evaluator neither calls nor records it until every non-deferred gate of the phase has passed or been skipped in that pass. It fails closed on its timeout (default 30 minutes).

## Options considered

- **Trailer and labels only.** No extra call, but both depend on someone remembering at merge time, and a forgotten flag fails open. Rejected.
- **Paths only, dropping the trailer and labels.** Simpler, but a migration can live outside a fixed directory (a data fix in code, a schema change in another tool's format), and existing configurations rely on the trailer. Both stay as extra signals.
- **Read the files of each commit.** One call per commit for what one compare answers for the whole range, and it would count files a later commit in the range reverted. Rejected.
- **Wait on every failed file comparison.** A comparison that fails for good (a base GitHub no longer has, a truncated list) would hold the app's deploys indefinitely. Those conditions flag instead; transient errors wait, as for commit reads.
- **Flag on every failed file comparison.** Never stalls, but a flag stays on the deployment for good and withholds automatic rollback, so one brief GitHub error would give up automatic recovery for that release. Rejected.
- **Head commit only.** One call fewer, but busy merge periods are exactly when a migration commit is superseded without its own deployment. Rejected.
- **Flag on tracked commits as well.** A second source of truth and a settle signature change, with no reader that needs it. Rejected.
- **Base detection on the last release that reached the cluster.** Also closes the batching gap, but re-reads more commits on every green push and still needs a fallback for apps with no successful release. Carrying stored flags is one indexed query. Rejected.
- **OR the superseded rows' flags into the winner when batching.** Misses a flagged deploy that fails before its pin and puts migration policy into the queue. Rejected.
- **Fail open on GitHub errors.** Keeps deploys moving during an outage, but an operator who opted in relies on the guard; a stalled deploy with a loud log is noticed, a silently unflagged one is not. Rejected.
- **A generic `confirm` field.** Would become a blanket override for every future prompt. A field named for the risk cannot be reused by accident.
- **doorstep runs the backup as a Kubernetes Job.** A cluster write, against the core principle. An outbound request to an operator endpoint is not; whatever runs the backup is the operator's.
- **A synchronous webhook, or a callback route.** The 30 second gate cap rules out a long synchronous request; a callback needs a new authenticated inbound route. One idempotent endpoint polled with the same request serves trivial receivers (`200` when done) and asynchronous ones (`202`, then `200`). Push-style completion can use the external gate API.
- **No deferral.** The backup would fire while CI is still running or a window holds the deploy for days, producing a stale backup and burning its timeout.

## Consequences

- Rollbacks across migrations need one explicit extra step; automatic recovery is not available for flagged releases.
- Apps that opt in need *Pull requests: read* on their repositories for labels, and their deploys stop while GitHub cannot be read for commits or pull requests; `doorstep_migration_detection_failures_total` makes that alertable.
- With paths, the first deploy of an app, a deploy after its source repository changes, a release of 300 changed files or more, and one whose base GitHub no longer has are flagged. Each such release gets a backup, needs a confirmation to roll back across, and is never rolled back automatically.
- Paths only apply to ranges inspected after the configuration loads. A deploy queued before `paths` was added and then superseded or batched away was checked only for the trailer and labels, so the next release does not see its migration files; adding `paths` while the app's queue is empty avoids that.
- A migration outside the configured paths is still missed unless the trailer or a label marks it.
- A release following a flagged one still in the queue is flagged too, even if the flagged one deploys on its own, so it may take one redundant backup.
- Over-flagging costs a confirmation, a backup, and automatic rollback for that release.
- Manual deploys reuse intake's detection ([ADR 0019](0019-manual-deploys-and-cancellation.md)).
- Backup receivers must be idempotent on the key, or answer within 20 seconds.
