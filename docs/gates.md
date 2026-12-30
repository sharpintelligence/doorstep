# Gates

Gates decide whether a deployment may continue. **Before** gates must pass before the pin is written; **after** gates must pass once Argo CD has synced it. For an app with [staging](staging.md), **staging** gates must pass against the candidate in its temporary namespace before the pin. The defaults are `checks` before, `staging-health` (a `health` gate) in staging and `health` after. Settings are in [configuration.md](configuration.md#gate-settings).

| Gate | Phase | Passes when | On rollbacks |
| --- | --- | --- | --- |
| [`checks`](#checks) | before | the commit's required checks succeeded | skipped |
| [`lock`](#lock) | before | no freeze lock covers the app | skipped |
| [`schedule`](#schedule) | before | inside the deploy windows | skipped unless `apply_to_rollbacks` |
| [`backup`](#backup) | before | the app's backup finished | skipped unless `apply_to_rollbacks` |
| [`external`](#external) | any | another system posted `passed` | skipped unless `apply_to_rollbacks` |
| [`health`](#health) | after, staging | the Application is synced and healthy | runs |
| [`soak`](#soak) | after, staging | it stays healthy for `duration` | skipped |
| [`prometheus`](#prometheus) | after | a PromQL query stays good | skipped |
| [`job`](#job) | after, staging | a PostSync validation Job succeeded | skipped |

## How gates behave

- Every gate of a phase is evaluated on each poll and shown in the UI. The phase fails if any gate failed, waits if any is pending, and passes otherwise.
- A verdict is final: a passed gate is not run again.
- `lock` and `schedule` have no timeout: the deployment waits at the head of its queue. Every other gate fails when still pending at its `timeout`, counted from its first evaluation.
- A gate that errors (Prometheus or GitHub unreachable) stays pending and retries, so a blip never fails a deploy; an outage longer than the timeout does.
- `health`, `soak` and `job` wait while Argo CD cannot reach the Git or Helm repository (the same outage that makes a sync wait `repository_unreachable`, [operating.md](operating.md#deploys)): they stay pending without judging the Application, and their timeout counts from the last evaluation that saw the outage, so an outage never fails them; in the staging phase `staging.timeout` still ends the wait.
- A rollback re-pins a digest that already passed its gates, so most gates are skipped for it, and the skips are recorded. `health` always runs.
- When a deployment fails, is cancelled, superseded or skipped, each of its gates still pending ends as `not_evaluated`, keeping its last message, on the deployment page and in the API; gates that finished keep their result.

Every result is mirrored to a GitHub commit status `doorstep/<app>/<phase>/<gate>` (for example `doorstep/blog/after/health`) on the deployed commit, unless `source.statuses: false`. Descriptions are fixed (`Gate passed`) because anyone who can read the repository sees them; `source.status_messages: true` posts the gate's message instead. A `not_evaluated` gate's status is set to `error` with `Not evaluated: deployment failed` (or `cancelled`, `superseded`, `skipped`), and so is a gate that reports pending after the deployment ended. doorstep records each status GitHub accepted, and each one GitHub refused: no access (the GitHub App is not installed or suspended, or answers `403` or `404`) or a status it cannot take (`422`, for example for a commit GitHub does not know). A refused status is not tried again until the gate's status changes. After access is fixed, a gate of a running deployment is posted at its next change and later deployments post as usual; statuses of deployments that had already ended are not posted. If doorstep stops before posting the update, cannot read the deployment's gate results then, has more than 1024 statuses waiting, or GitHub keeps failing (`5xx` or a network error), GitHub keeps showing the gate's previous status, or none, until the gate next changes or doorstep next settles it. At startup and every 5 minutes doorstep marks gates still pending on a deployment that already ended as `not_evaluated`, then posts every gate status of deployments that ended in the last 7 days that GitHub has neither accepted nor refused, for up to 50 deployments, newest first: the verdict of each gate that finished (`passed`, `failed` or `skipped`), whatever the deployment's outcome, and `error` for each gate left `pending` or `not_evaluated` by a deployment that failed, was cancelled, superseded or skipped. So after an outage the commit gets every after-gate verdict of the deployments that ran during it. It leaves out a gate that a later deployment of the same app on the same commit has also run, because that status belongs to the later deployment now. A status GitHub accepted or refused is not posted again, so a pass after everything was posted posts nothing. Verdicts of deployments that had ended before upgrading to this behaviour count as posted, so the upgrade posts none of them again. The log line `settled gates of ended deployments` gives the counts. Whatever GitHub shows, the deployment's page and `doorstep deployment` show its gates and events, which are authoritative. doorstep's own `doorstep/` statuses never count as CI.

## Staging gates

`gates.staging` runs while the deployment is `staging`, once the run's Application exists, is synced and has no operation running. `health` and `soak` read the staging Application instead of `argocd.application`; a `job` gate without `job.namespace` reads its Job in the staging namespace, which the staging overlay must let doorstep read (a RoleBinding in the overlay, or `components/job-gate`). `external` gates accept reports only while the deployment is `staging`. `checks`, `schedule`, `backup` and `lock` stay before gates, and `prometheus` stays an after gate, because staging has no production traffic.

A staging gate without its own `timeout` runs until `staging.timeout` (default `30m`) runs out, which also covers the database recovery. When the configured staging gates have passed, doorstep adds `staging-lock`, a `lock` gate that is pending while a freeze covers the app: the staging environment is torn down and the deployment waits in `staging` until the freeze is lifted, then pins without staging again ([staging.md](staging.md#freezes)).

## checks

Passes when the commit's required checks (`source.required_checks`, or every check) succeeded. Commits queued from merges have already passed; a manual deploy of an untracked commit is checked live.

## lock

Pending while a [freeze lock](operating.md#freezing-deploys) covers the app. The queue already refuses to start frozen deploys; this gate only makes the freeze visible as a result and a commit status.

## schedule

Allow and deny windows, each opening at a cron time for `duration`:

```yaml kubernetes
- type: schedule
  timezone: Europe/London
  windows:
    - {effect: allow, name: business hours, cron: "0 9 * * 1-5", duration: 8h}
    - {effect: deny, name: weekend, cron: "0 17 * * 5", duration: 63h}
```

Any active `deny` holds the deploy; if `allow` windows exist, one must be active. A deploy already past its before gates is not stopped when a window closes. Cron times are wall-clock in the window's time zone, so a firing inside a daylight-saving change is skipped or fires twice; avoid 01:00 to 03:00 local, or use `UTC`.

## health

Passes when the Application is `Synced` and `Healthy` with no operation running. `Degraded` for a minute or more fails it; anything else is pending until the timeout. The minute of grace is because Argo CD can briefly show the previous version as degraded right after a sync. The syncing step before the after gates applies the same minute ([operating.md](operating.md#deploys)), so a release that stays degraded fails there and the health gate sees one that became healthy first.

## soak

Passes once the Application has stayed synced and healthy for `duration` from the first healthy observation. Brief `Progressing` or `OutOfSync` does not restart the clock; `Degraded` does, and a minute of it fails the gate. So does Argo CD losing its route to the repository, without failing: the soak starts again once Argo CD can compare the Application again.

## prometheus

Samples an instant query every `interval` (after `initial_delay`) and passes after `success_threshold` good samples in a row, or fails after `failure_threshold` bad ones. With the defaults that is about four minutes of good samples. The query must return a single value; aggregate with `sum`, `max` or `min`. The range selector in the query (`[5m]`) is the measurement window.

A sample is good when it meets `condition` (such as `"< 0.05"`) and, if set, stays within `baseline` of the pre-deploy average:

- `direction: increase` (higher is worse): value ≤ baseline + |baseline| × `ratio` + `absolute`.
- `direction: decrease`: value ≥ baseline − |baseline| × `ratio` − `absolute`.

An empty result or NaN counts neither way by default (`no_data: pending`), so the timeout eventually fails the gate; a misspelt metric never passes. For error rates, `or vector(0)` turns "no errors" into 0. A query Prometheus rejects as invalid fails the gate at once.

## job

Uses a Kubernetes Job you declare in the app's manifests as an Argo CD PostSync hook (smoke tests, API checks). doorstep never creates it; it reads the Job's status:

```yaml kubernetes
apiVersion: batch/v1
kind: Job
metadata:
  name: web-smoke-test
  annotations:
    argocd.argoproj.io/hook: PostSync
    argocd.argoproj.io/hook-delete-policy: BeforeHookCreation
spec:
  backoffLimit: 2
  activeDeadlineSeconds: 600
  template:
    spec:
      restartPolicy: Never
      containers:
        - name: smoke
          image: ghcr.io/example-org/web-smoke@sha256:0000000000000000000000000000000000000000000000000000000000000000
```

- Give it a fixed `metadata.name` matching `job.name`, in `job.namespace` (the workload's namespace, not Argo CD's).
- Keep `BeforeHookCreation`. A Job deleted before doorstep reads it (`HookSucceeded`, a short `ttlSecondsAfterFinished`) leaves the gate pending until it times out.
- Argo CD keeps the sync running while the hook runs, so `argocd.sync_timeout` must cover rollout plus Job.
- A resource that never becomes `Healthy` and never `Degraded`, such as a DaemonSet rollout that does not complete, keeps the sync `Running` with no end and blocks the rollback from being applied; see [A rollback that Argo CD does not apply](operating.md#a-rollback-that-argo-cd-does-not-apply).
- `Complete` passes and `Failed` fails with the Job's reason. A Job older than the latest sync is ignored as stale.
- Unrelated commits may reach the GitOps branch during or after the sync. The gate still judges the Job of the finished sync while the Application stays `Synced` and the app's pin file has not changed from the pin commit to the synced revision. When that cannot be shown (the pin file changed, or GitHub lists 300 or more changed files), the gate stays pending until its timeout, with `reports no sync operation`. A self-heal or a partial sync runs no hooks, so after one the Job is stale until a full sync runs it again.
- Argo CD runs the hook only when it syncs, and it syncs only when a resource it compares changed. Hooks are not compared, so a deploy that changes only the hook (such as the promotion that first adds it) or nothing Argo CD renders reaches its pin with no sync operation and the Job does not run. The gate then fails at once as `configuration`, which is not rolled back, instead of waiting for its timeout. To finish such a deploy, sync the Application in Argo CD (the UI's Sync, or `argocd app sync <application>`) so the Job runs, then deploy the same commit again with `doorstep deploy <app> <sha>`: the pin is already in place, so the gate judges the Job that sync ran. Ship a new hook together with a change to a synced resource, for example a bumped annotation on the Deployment, so it never comes to that.
- It needs `get` on Jobs: add `components/job-gate` ([install.md](install.md#argo-cd-access)). doorstep reads no logs; `job.logs_url` adds a link to yours.

## external

Waits for another system (an end-to-end suite, a change-approval tool) to post a verdict:

```sh
doorstep token create --name ci-e2e --role reporter --expires-in 2160h
curl -fsS -X POST -H "Authorization: Bearer $TOKEN" -H "Content-Type: application/json" \
  -d '{"status":"passed","message":"e2e green","url":"https://ci.example.com/runs/1234"}' \
  "https://doorstep.example.com/api/v1/apps/blog/commits/$GITHUB_SHA/gates/e2e"
```

- `status` is `pending`, `passed` or `failed`; `message`, `url` and a `details` object are optional.
- A test job can start when the `doorstep/<app>/after/e2e` commit status turns pending. Reports to an after gate are accepted only once the deployment is verifying, and to a staging gate only while it is staging (`409 gate_not_ready` otherwise).
- `passed` and `failed` are final; repeating the same verdict is a harmless `200`. A final verdict usually makes the waiting deployment continue within seconds, on whichever doorstep replica holds it, instead of at its next check. A report that lands while doorstep is in the middle of checking that deployment waits for the next check.
- List the token in the gate's `reporters`. Without it any `reporter` token can pass any external gate of any app.
- The default `timeout` is `24h`. Give approvals in `before` longer and tests in `after` (the new version is already live) shorter.

## backup

Takes a database backup right before the pin and holds the deploy until it finishes. By default it runs only for releases [flagged as not safely reversible](operating.md#releases-that-cannot-be-rolled-back-safely) (`when: migration`); `when: always` runs it for every deploy. It runs after every other before gate has passed, so the backup is fresh; for an app with [staging](staging.md) that is also before staging starts, so the staging database can recover from it. It fails when the backup fails or is still running at its `timeout` (`30m`); nothing is pinned either way.

Name the backup the app already has, in one of three forms:

```yaml
gates:
  before:
    - type: backup
      cronjob: blog/db-backup
```

- **`cronjob: <namespace>/<name>`** starts a run of an existing CronJob, like `kubectl create job --from=cronjob/<name>`: a Job named `doorstep-<deployment>-<gate>-<run id>` from the CronJob's job template, owned by the CronJob, with the labels `app.kubernetes.io/managed-by: doorstep`, `doorstep/app`, `doorstep/deployment`, `doorstep/gate` and `doorstep/run` (a random run id). `Complete` passes and `Failed` fails with the Job's reason. Keep the CronJob's history limits above 0 and any `ttlSecondsAfterFinished` above a few minutes: a Job removed before doorstep reads its result fails the gate.
- **`cnpg: <namespace>/<cluster>`** creates a CloudNativePG `Backup` of that cluster with the same name and labels. The method follows the cluster: its WAL archiver plugin (such as Barman Cloud) if it has one, otherwise `barmanObjectStore`, otherwise `volumeSnapshot`; a cluster with none fails the gate. Phase `completed` passes; `failed` fails with the Backup's error.
- **`webhook`** asks your own endpoint to take it, [below](#backup-webhook), for anything else.

The first two need `components/backup-gate` and a RoleBinding in that namespace ([install.md](install.md#argo-cd-access)). A missing CronJob or cluster, a request Kubernetes rejects (`400`, `422`, such as an admission policy denying the Job), or an existing object with the run's name but another `doorstep/run` label fails the gate at once. Other API errors, `403` and `5xx` included, are retried until the timeout. Old Jobs follow the CronJob's history limits.

After a `cnpg` run succeeds, doorstep deletes older `Backup` objects it created for the same cluster, keeping the newest `keep` (default `3`, the new one included; `keep: 0` turns this off):

```yaml
- type: backup
  cnpg: api/api-db
  keep: 5
```

It deletes a `Backup` only if it carries `app.kubernetes.io/managed-by: doorstep` and this app's `doorstep/app` label, belongs to this cluster, used a plugin or `barmanObjectStore`, and is in phase `completed`. Backups you or a `ScheduledBackup` created, running or failed ones, and the run that just finished are never touched. Deleting a `Backup` removes only the Kubernetes object: CloudNativePG does not delete the backup from the object store, so it stays in the bucket, recovery from the object store can still use it, and the cluster's or `ObjectStore`'s `retentionPolicy` still decides when it goes; set one, or the bucket grows. When the run used `volumeSnapshot`, doorstep deletes nothing, and it never deletes a `volumeSnapshot` Backup: a `Backup` can own its `VolumeSnapshot`s (`snapshotOwnerReference: backup`), so deleting it would delete them. Volume snapshots have no retention policy, so prune those Backups and snapshots yourself. A failed delete is logged as a warning and recorded in the gate's evidence; the gate still passes and the next run tries again.

### Backup webhook

doorstep only sends HTTP; whatever takes the backup is yours.

doorstep `POST`s the same JSON on its first call and every poll (at most every 15 seconds, 20 second timeout):

```json
{
  "event": "backup.requested",
  "gate": "backup",
  "requested_at": "2026-11-24T12:00:00Z",
  "deployment": {"id": 44, "number": 9, "app": "blog", "environment": "default", "kind": "deploy",
    "commit": {"repository": "example-user/blog", "sha": "0123..."},
    "image": {"repository": "ghcr.io/example-user/blog", "tag": "0123...", "digest": "sha256:..."},
    "migration": true, "migration_reason": "label db-migration on #12 (0123456)"}
}
```

A rollback of an app with several images also has `images`, and the `digest` in `image` then identifies the whole set. The request has the headers `X-Doorstep-Event: backup`, `X-Doorstep-Signature-256` (as for [webhooks](notifications.md#webhooks)) and `Idempotency-Key`, which stays the same for every poll of one request.

| Answer | Verdict |
| --- | --- |
| `202`, or `2xx` with `{"status": "running"}` | pending, asked again |
| other `2xx`, including `202` with `{"status": "succeeded"}` | passed |
| body `{"status": "failed"}`, `3xx`, or `4xx` other than `408`, `425`, `429` | failed |
| `408`, `425`, `429`, `5xx`, timeout | retried |

A receiver either answers within 20 seconds, or starts one backup per `Idempotency-Key`, answers `202` while it runs and then the result. Verify the signature first. Optional `message` and `reference` fields appear in the gate message.
