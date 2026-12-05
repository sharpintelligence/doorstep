# 0015: Migration-aware releases

- Status: Accepted
- Date: 2026-12-04

## Context

A rollback re-pins an earlier image ([ADR 0002](0002-rollback-is-a-new-deployment.md)). If the release being rolled back ran database migrations, the earlier image meets a schema it was not written for. Rolling back is often still right (the migration was additive, the code is the problem), but a person must decide knowingly, and automatic rollback must not decide for them. Operators also want a fresh backup right before such a release goes out. Most apps with a database already back it up on a schedule (a CronJob, a CloudNativePG `ScheduledBackup`), so the gate should trigger that backup rather than need a receiver built in front of it.

Constraints: doorstep never writes deployment state to the cluster ([ADR 0001](0001-go-and-core-design.md), decision 2); git is the source of truth for what is pinned; intake drops stale pushes and supersedes commits that never went green, so a release can contain merges that never had their own deployment; the evaluator calls every pending gate of a phase on every pass with a 30 second cap per call; `gates` may not import `notify`.

## Decision

- **The flag describes the whole release.** When a commit's checks turn green, intake inspects every commit between the app's previously enqueued deploy commit (its newest `deploy` row) and the new head: one GitHub compare (at most 50 commits) and, when labels are configured, one `commits/{sha}/pulls` call per commit. Without a usable base (no earlier deploy; compare `behind`, `identical` or `404`) only the head is inspected. A range over 50 commits is flagged conservatively. Because that base may never have reached the cluster (batched away, or failed before its pin), intake also carries forward the flag of every flagged `deploy` row newer than the last one that reached the cluster and not released itself (`Store.UnreleasedMigrations`).
- **Recognition is opt-in per app** (`apps[].migrations`): pull request labels, counted only on merged pull requests into the app's branch, and a `Doorstep-Migration: true|yes` commit trailer, on by default when the block exists. Without the block nothing is detected and no extra API calls are made.
- **Detection fails closed.** It runs in intake's settle step, outside the Postgres transaction, only for a `success` evaluation. On any GitHub error the commit is neither settled nor enqueued, and the next check event or poll retries.
- **The flag lives on the deployment** (`deployments.migration`, `migration_reason`), not on tracked commits. Superseded deployments keep their rows and the release that superseded them carries their flag.
- **Crossing is pure SQL.** A rollback from `current` to `to` crosses the target's flagged `deploy` rows created after `to`'s commit was first enqueued, not of `to`'s commit, and no newer than `current` (`Store.MigrationsBetween`). Rolling back to a flagged release, or forward, crosses nothing.
- **Confirmation.** A crossing rollback without `confirm_migration_rollback` (CLI `--confirm-migration-rollback`) answers `409 migration_confirmation_required` and writes nothing. `deployer` suffices. A confirmed rollback is itself flagged and audits the crossed deployments.
- **Automatic rollbacks across a flagged release are withheld**: the deploy fails with a reason telling the operator how to roll back by hand, and notifies.
- **The backup gate triggers the app's existing backup.** A `before` gate of type `backup` names exactly one source. `cronjob: <namespace>/<name>` creates a Job from that CronJob's job template, owned by the CronJob, as `kubectl create job --from=cronjob/<name>` does. `cnpg: <namespace>/<cluster>` creates a CloudNativePG `Backup` of the cluster with the method the cluster is configured for: its WAL archiver plugin, else `barmanObjectStore`, else `volumeSnapshot`. The run is named `doorstep-<deployment>-<gate>-<attempt>` and labelled with app, deployment and gate, so a create whose answer was lost is retried under the same name (`409 AlreadyExists` reads the existing run) and an explicit re-run starts the next attempt. Each pass reads the Job's `Complete` or `Failed` condition, or the Backup's phase. A missing source, a cluster without a backup method, or a run deleted before it finished fails the gate; API errors stay pending.
- **Triggering an existing backup is not a deployment write.** The principle that git is the source of truth protects deployment state: what images run with which manifests. A backup run changes none of it, and its spec is the app's own, already reviewed in git and applied by Argo CD. doorstep still never applies manifests, changes workloads or triggers syncs. The access is an opt-in ClusterRole (`components/backup-gate`: `get` on CronJobs and CloudNativePG Clusters, `get` and `create` on Jobs and Backups) that operators bind with a RoleBinding in each namespace holding a backup.
- **A webhook covers every other backup.** `webhook` POSTs a signed JSON request to an operator endpoint and polls by re-POSTing it with an `Idempotency-Key` that is stable for one request (it includes `requested_at`, so an explicit re-run gets a fresh key) until the receiver reports success. A signing secret is required.
- **Every form** runs for flagged releases by default, for rollbacks only on request, and is *deferred*: the evaluator neither calls nor records it until every non-deferred gate of the phase has passed or been skipped in that pass. It fails closed on its timeout (default 30 minutes).

## Options considered

- **Head commit only.** One call fewer, but busy merge periods are exactly when a migration commit is superseded without its own deployment. Rejected.
- **Flag on tracked commits as well.** A second source of truth and a settle signature change, with no reader that needs it. Rejected.
- **Base detection on the last release that reached the cluster.** Also closes the batching gap, but re-reads more commits on every green push and still needs a fallback for apps with no successful release. Carrying stored flags is one indexed query. Rejected.
- **OR the superseded rows' flags into the winner when batching.** Misses a flagged deploy that fails before its pin and puts migration policy into the queue. Rejected.
- **Fail open on GitHub errors.** Keeps deploys moving during an outage, but an operator who opted in relies on the guard; a stalled deploy with a loud log is noticed, a silently unflagged one is not. Rejected.
- **A generic `confirm` field.** Would become a blanket override for every future prompt. A field named for the risk cannot be reused by accident.
- **Webhook only.** Keeps doorstep out of the cluster entirely, but every operator must build, secure and run a receiver in front of a backup that already exists, so migration releases tended to ship without one. Kept for backups that are neither a CronJob nor a CloudNativePG cluster.
- **doorstep runs its own backup Job** from an image and spec in its configuration. Puts database credentials, storage and a pod spec into doorstep's config, outside the app's review, and duplicates a backup the app already runs. Triggering the app's own backup reuses what is reviewed and scheduled.
- **Name a CloudNativePG `ScheduledBackup` instead of the cluster.** Would copy the method from the schedule, but a cluster can archive WAL without one, and the cluster's own configuration already says which method works.
- **A synchronous webhook, or a callback route.** The 30 second gate cap rules out a long synchronous request; a callback needs a new authenticated inbound route. One idempotent endpoint polled with the same request serves trivial receivers (`200` when done) and asynchronous ones (`202`, then `200`). Push-style completion can use the external gate API.
- **No deferral.** The backup would fire while CI is still running or a window holds the deploy for days, producing a stale backup and burning its timeout.

## Consequences

- Rollbacks across migrations need one explicit extra step; automatic recovery is not available for flagged releases.
- Apps that opt in need *Pull requests: read* on their repositories for labels, and their deploys stop while GitHub cannot be read; `doorstep_migration_detection_failures_total` makes that alertable.
- A release following a flagged one still in the queue is flagged too, even if the flagged one deploys on its own, so it may take one redundant backup.
- Over-flagging costs only a confirmation or a backup.
- Manual deploys reuse intake's detection ([ADR 0019](0019-manual-deploys-and-cancellation.md)).
- Backup receivers must be idempotent on the key, or answer within 20 seconds.
- Binding `doorstep-backup-runner` gives doorstep cluster write credentials in that namespace: creating a Job is as powerful as running a pod with the namespace's ServiceAccounts and Secrets. The binding is per namespace and opt-in, and doorstep only ever creates Jobs from the named CronJob.
- Doorstep-started Jobs follow the CronJob's history limits; a limit of 0, or a short `ttlSecondsAfterFinished`, can delete a Job before doorstep reads it and fails the gate. Backups stay until the operator's retention deletes them.
