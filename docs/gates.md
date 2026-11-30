# Gates

A gate decides whether a deployment may continue. Gates run in two phases:

- **before** gates must pass before the pin is written. Default: `checks` (CI succeeded on the commit).
- **after** gates must pass, once Argo CD has synced the pin, for the deployment to succeed. Default: `health` (the Application is synced and healthy).

Which gates an app runs, with names and timeouts, is set in the configuration ([configuration.md](configuration.md#gates)). Every evaluation is recorded, so each verdict has an explanation ([ADR 0001](decisions/0001-go-and-core-design.md), decision 4). Every result is also mirrored to a [GitHub commit status](#github-commit-statuses).

## Results

A gate result is the latest verdict of one named gate for one deployment (table `gate_results`, [database.md](database.md#gate_results)):

| Field | Meaning |
| --- | --- |
| `Name`, `Type`, `Phase` | from the configuration; names are unique per app across both phases |
| `Status` | `pending`, `passed`, `failed` or `skipped` (`skipped` counts as passed) |
| `Message` | short explanation |
| `Evidence` | JSON details behind the verdict |
| `StartedAt`, `FinishedAt`, `UpdatedAt` | when it started waiting, reached its verdict, and was last evaluated (database clock) |

A rollback of the same commit gets its own results. Every status change also appends a `gate` event to the deployment's history.

## Evaluating a phase

The engine evaluates every gate of a phase in configured order on each poll; a pending or failing gate does not stop the others, so the UI always shows all of them. The phase verdict is `failed` if any gate failed, else `pending` if any is pending, else `passed` (also with no gates). Results of gates since removed from the configuration are ignored.

### Sticky results and re-evaluation

- A gate with a verdict (`passed`, `failed`, `skipped`) keeps it and is not run again, so a passed CI gate cannot flap.
- A `pending` gate runs again on every poll.
- `Reevaluate` reruns every gate of the phase. The engine uses it when a rollback had to re-pin, so `health` judges the new pin commit ([engine.md](engine.md#rollbacks)). A gate going back to `pending` restarts its clock.

Gates that need state across polls (a soak start, the start of a degradation) keep it in their evidence, so it survives restarts.

### Deferred gates

A deferred gate (only `backup`) is called only once every other gate of its phase, and every deferred gate listed before it, has passed or been skipped, wherever it is listed. Nothing is recorded until then, so its timeout starts when it is first called. This keeps a backup from being taken while CI runs or a deploy window holds the deploy.

### Timeouts

Each gate has a `timeout` measured from its first evaluation on the database clock. A gate still `pending` when it runs out is `failed` with `timed out after <timeout>`, keeping its last evidence.

| Gate | Default timeout |
| --- | --- |
| `checks`, `backup` | `30m` |
| `health`, `job` | `10m` |
| `soak` | `duration` + `10m` |
| `prometheus` | `initial_delay` + `success_threshold` × `interval` + `10m` |
| `external` | `24h` |
| `lock`, `schedule` | none: a freeze can last days |

### Errors

A gate that cannot reach a verdict (an error, a panic, invalid or oversized evidence, or no answer within 30 seconds) stays `pending` with `evaluation error: <reason>`, is logged at `warn` and counted in metrics. A short Prometheus or GitHub blip therefore never fails a deploy, but an outage that outlasts the gate's timeout does, and a failed after gate fails the deploy.

A call that gives no answer within 30 seconds is abandoned (`gate call abandoned while still running`). Until it returns, later polls record `previous call has not returned yet` instead of calling that gate again for that deployment.

### Rollbacks

A rollback re-pins a digest that already passed its gates, but still waits for Argo CD ([ADR 0001](decisions/0001-go-and-core-design.md), decision 5). For a rollback, `checks`, `lock`, `soak`, `prometheus` and `job` are recorded as `skipped` (`skipped for rollback`) without being called; `schedule`, `external` and `backup` are skipped unless they set `apply_to_rollbacks: true`. `health` always runs. The skips are recorded, so a rollback's history shows what it bypassed.

## Built-in gates

| Type | Phase | Metrics kind | On rollbacks | Reads |
| --- | --- | --- | --- | --- |
| [`checks`](#checks) | before | `ci` | skipped | tracked commits, then GitHub |
| [`lock`](#lock) | before | `lock` | skipped | freeze locks |
| [`schedule`](#schedule) | before | `schedule` | skipped unless `apply_to_rollbacks` | the clock |
| [`health`](#health) | after | `argocd` | runs | the Argo CD Application |
| [`soak`](#soak) | after | `soak` | skipped | the Argo CD Application |
| [`prometheus`](#prometheus) | after | `metrics` | skipped | a Prometheus server |
| [`job`](#job) | after | `job` | skipped | a Kubernetes Job declared as an Argo CD PostSync hook |
| [`external`](#external) | either | `external` | skipped unless `apply_to_rollbacks` | reports posted through the API |
| [`backup`](#backup) | before (deferred) | `backup` | skipped unless `apply_to_rollbacks` | an operator-owned webhook |

Everything but `checks` and `health` is opt-in. Gates never put credentials in messages or evidence.

### Wiring

For contributors: `internal/cli/gates.go` builds the evaluator. `gateRegistrars()` lists one registrar per gate type (`registerBuiltinGates`, Prometheus, `registerJobGateFromDeps`, `registerExternalGateFromDeps`, `registerBackupGateFromDeps`) and `gateObservers()` the observers, including the [commit status mirror](#github-commit-statuses). A new gate type adds one entry there and a constructor in its own file. The gates read the world through small ports in `internal/gates` (`TrackedChecks`, `LiveChecks`, `FreezeReader`, `ApplicationReader`, `MetricsQuerier`, `ExternalReports`, `JobReader`), filled by adapters in `internal/cli`. A configured gate type with no registration fails startup with `unknown gate type "<type>"`, never a silently passing gate.

### checks

CI must have succeeded on the deployment's commit.

| Situation | Verdict |
| --- | --- |
| the commit is tracked for this target and its recorded checks are `success` | `passed`, without calling GitHub |
| otherwise, GitHub reports `success` / `pending` / `failure` | `passed` / `pending` / `failed` |

Intake only queues commits whose checks are green, so webhook and poll deploys pass at once. A manual deploy of a commit intake never saw is read live from GitHub. Which checks count follows intake: `source.required_checks` if set, else every check on the commit ([configuration.md](configuration.md#apps)). The message names up to five failing or pending checks.

### lock

Holds a deployment while a [freeze lock](locks.md) covers its target: `pending` with `frozen by <owner>: <reason>` (or `globally frozen by ...`), otherwise `passed` with `no freeze`. The queue already refuses to claim a frozen deploy ([ADR 0004](decisions/0004-freeze-locks.md)), so this gate only makes the freeze visible as a gate result and a GitHub status.

### schedule

Deploy windows as cron expressions with allow and deny periods ([configuration.md](configuration.md#deploy-windows)):

```yaml
gates:
  before:
    - type: checks
    - type: schedule
      timezone: Europe/London
      windows:
        - effect: allow
          name: business hours
          cron: "0 9 * * 1-5"
          duration: 8h
        - effect: deny
          name: weekend
          cron: "0 17 * * 5"
          duration: 63h
```

A window is active from each cron firing for `duration` (elapsed time, start inclusive, end exclusive).

| Windows active now | Verdict | Message |
| --- | --- | --- |
| any `deny` | `pending` | `deploys are frozen until <end> (<name or cron>)` |
| no `deny`; `allow` windows exist but none is active | `pending` | `outside deploy windows; next opens <time>` |
| an `allow`, no `deny` | `passed` | `inside deploy window until <end> (<name or cron>)` |
| none, and no `allow` windows exist | `passed` | `no deny window is active` |

- Deny wins. Overlapping or touching firings are reported as one window.
- A pending deployment waits at the head of its queue and starts on the first poll after the window opens.
- Windows stop the start of a deploy, not a deploy in flight: a pass is sticky.
- No timeout.
- Rollbacks are `skipped` unless `apply_to_rollbacks: true`, so recovery passes a freeze by default.

**Daylight saving.** Firings are wall-clock times in the window's time zone (`robfig/cron`, five fields, the parser Kubernetes CronJobs use; [ADR 0011](decisions/0011-built-in-gates-and-deploy-schedules.md)). A firing in the spring-forward gap is skipped that day; one in the fall-back overlap fires twice. Avoid windows starting between 01:00 and 03:00 local time, or use `UTC`.

### health

The Argo CD Application (`argocd.namespace`/`argocd.application`) must be synced and healthy.

| Application | Verdict |
| --- | --- |
| `Synced`, `Healthy`, no operation running | `passed` |
| `Degraded`, one minute or more after it was first seen `Degraded` with no synced and healthy observation since | `failed` (`... stayed degraded for 1m0s: <health message>`) |
| anything else (`Progressing`, `OutOfSync`, `Missing`, `Degraded` under a minute, not found, ...) | `pending` until the timeout |

The one-minute grace exists because right after a sync Argo CD can still show the previous version's `Degraded` state, and a false failure would trigger a rollback. The degradation start survives `Progressing` and other non-healthy observations, so a crash-looping app flapping between `Degraded` and `Progressing` fails after a minute rather than at the timeout.

The gate does not compare the Application's revision with the pin commit (other apps' pins move it in a shared GitOps repository); the engine's syncing step has already checked the pin is synced.

### soak

The Application must stay healthy for `duration` after the deploy. The gate reads the Application itself, so it catches a regression that appears after `health` passed.

- The clock starts at the first synced and healthy observation. Brief `Progressing`, `OutOfSync` or not-found observations do not reset it, so autoscaling does not restart the soak.
- Any `Degraded` observation resets it; one minute of `Degraded` fails the gate, as for `health`.
- It passes once `duration` has elapsed and the Application is synced and healthy at that moment. Until then: `soaking until <time>`.
- Default timeout `duration` + `10m`.

### prometheus

Evaluates a PromQL expression after the deploy and passes once it has been good for long enough, optionally against the pre-deploy level ([ADR 0013](decisions/0013-prometheus-query-gate.md)). Servers and credentials come from the top-level `prometheus` list ([configuration.md](configuration.md#prometheus)).

```yaml
gates:
  after:
    - type: health
    - type: prometheus
      name: error-rate
      query: sum(rate(http_requests_total{app="api",code=~"5.."}[5m])) / sum(rate(http_requests_total{app="api"}[5m]))
      condition: "< 0.05"
      initial_delay: 2m
      baseline:
        ratio: 0.2
        absolute: 0.001
```

**Sampling.** At most one instant query per `interval` (default `1m`), the first `initial_delay` (default `0s`) after the gate's first evaluation, however many replicas poll. The range selector in the query (`[5m]`) is the measurement window; the gate does not average samples.

| Samples | Verdict |
| --- | --- |
| `success_threshold` (default `5`) successes in a row | `passed` |
| `failure_threshold` (default `3`) failures in a row | `failed` |
| otherwise | `pending` (`3/5 samples passed; latest 0.004 (want < 0.05; baseline limit <= 0.013)`) |

With the defaults the gate passes after about four minutes of good samples and fails after about two minutes of bad ones. Validation rejects a timeout no longer than `initial_delay` + (`success_threshold` - 1) × `interval`, which could never pass.

**A sample succeeds** when every configured comparison holds (at least one is required):

- `condition`: an operator (`<`, `<=`, `>`, `>=`, `==`, `!=`) and a number, such as `"< 0.05"`;
- `baseline`: the value stays within a margin of the pre-deploy level.

**Baseline.** The mean of the same query over `window` (default `30m`) before the deployment started, computed once on the first sample and reused. With `direction: increase` (default, higher is worse) a sample passes when *value* ≤ *baseline* + \|*baseline*\| × `ratio` + `absolute`; with `direction: decrease` when *value* ≥ *baseline* - \|*baseline*\| × `ratio` - `absolute`. `absolute` handles a zero baseline.

**No data.** An empty result or NaN (for example `0/0` with no traffic):

- `no_data: pending` (default): the sample counts neither way; the timeout eventually fails the gate.
- `no_data: fail`: the sample counts as a failure.

There is no "pass on no data", because a misspelt metric would pass forever. Where an absent series means zero, say so in the query:

```yaml
query: (sum(rate(http_requests_total{code=~"5.."}[5m])) or vector(0)) / sum(rate(http_requests_total[5m]))
```

When the baseline window has no data (a new app or metric), `baseline.no_data: ignore` (default) compares against `condition` only and says so in the message; `baseline.no_data: fail` fails at once with `no baseline data`.

**Result shape.** The query must return a scalar or exactly one series; aggregate with `sum`, `max` or `min`. More series leaves the gate `pending` with `query failed: query returned 2 series; aggregate it to a single value`.

**Errors.** A query Prometheus rejects as invalid (`400`/`422` with `bad_data`) fails the gate at once, since every sample would fail the same way. Anything else (network errors, timeouts, other `4xx`/`5xx`, malformed bodies) leaves it `pending` with the error in `last_error`, still at most one query per interval, until the timeout.

**Client.** `POST` to `<url>/api/v1/query` and `<url>/api/v1/query_range` (a path prefix in `url` is kept), 10 second timeout, 1 MiB response limit, no redirects, credentials re-read on every request so rotation needs no restart. Prometheus, Thanos, Mimir and VictoriaMetrics work. Evidence keeps the last 10 samples and never the server URL or credentials. Changing the server or query restarts the sampling.

### job

Runs your own validation (smoke tests, API checks) as a Kubernetes Job after the deploy and uses its result as the verdict. doorstep never creates the Job: you declare it in the app's manifests as an Argo CD [PostSync hook](https://argo-cd.readthedocs.io/en/stable/user-guide/resource_hooks/) with a fixed name, Argo CD runs it on every sync, and doorstep reads its status ([ADR 0016](decisions/0016-validation-job-gate.md)).

```yaml
gates:
  after:
    - type: health
    - type: job
      name: smoke
      timeout: 10m
      job:
        namespace: web-prod
        name: web-smoke-test
        logs_url: https://argocd.example.com/applications/{argocd_namespace}/{argocd_application}?resource=&node=batch%2FJob%2F{namespace}%2F{job}%2F0&tab=logs
```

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
          args: ["--base-url", "http://web.web-prod.svc"]
```

Verdicts, checked in this order:

| Job | Verdict |
| --- | --- |
| Application not found | `pending` |
| being deleted (Argo CD is replacing it) | `pending` |
| not an Argo CD PostSync hook | `failed`: a plain Job is not rerun on each deploy |
| the Application reports no sync operation | `pending` |
| missing or [stale](#freshness), and the latest sync ended `Failed` or `Error` | `failed`: the hook will not run for this sync |
| not found | `pending` |
| [stale](#freshness) | `pending`, waiting for Argo CD to rerun it |
| `Complete=True` | `passed` (`Job <ns>/<name> succeeded in <runtime>`) |
| `Failed=True` | `failed` with the Job's reason, such as `BackoffLimitExceeded` or `DeadlineExceeded` |
| suspended, or still running | `pending` |

Failed pods within `backoffLimit` keep the gate `pending`. A Job still missing or running at the gate's `timeout` (default `10m`) fails it. Read errors, including `401`/`403` when RBAC is missing, are [evaluation errors](#errors).

A Job counts as a PostSync hook when `argocd.argoproj.io/hook` lists `PostSync` (`PostSync,SyncFail` qualifies), or, without that annotation, when `helm.sh/hook` lists `post-install` or `post-upgrade`.

#### Freshness

A Job is fresh when it was created at or after the start of the Application's latest sync operation (both cluster timestamps, compared at whole seconds). An older Job is left over from an earlier sync: the latest one failed before PostSync, was a selective sync (no hooks), or is still running. An unchanged pin still works, because Argo CD starts no new operation for a commit that changes nothing in the Application.

**Requirements on the Job.**

- A fixed `metadata.name` (no `generateName`) equal to `job.name`, in `job.namespace`. `argocd.namespace` is where the Application lives, not the workload, which is why the namespace is explicit.
- The `BeforeHookCreation` delete policy. Do not use `HookSucceeded` or `HookFailed` or a short `ttlSecondsAfterFinished`: a Job deleted before doorstep reads it leaves the gate `pending` until it times out.
- Bound it with `activeDeadlineSeconds`; retry with `backoffLimit`.
- `argocd.sync_timeout` must cover the rollout plus the Job's runtime, because Argo CD keeps the sync running while PostSync hooks run ([argocd.md](argocd.md#timeouts)).

Hook Jobs do not count towards Application health, so a failed validation does not leave the Application `Degraded`.

**Logs.** doorstep reads no pod logs. `job.logs_url` is an optional link template; the rendered link is stored as `logs_url` in the evidence and returned by the API. Placeholders are escaped for their position in the URL; if one has no value (such as `{uid}` before the Job exists) no link is recorded.

| Placeholder | Value |
| --- | --- |
| `{app}` | the doorstep app name |
| `{namespace}`, `{job}` | `job.namespace`, `job.name` |
| `{uid}` | the Job's UID |
| `{deployment}` | the deployment ID |
| `{argocd_namespace}`, `{argocd_application}` | `argocd.namespace`, `argocd.application` |

Grafana with Loki works too: `https://grafana.example.com/explore?orgId=1&left=%7B%22queries%22%3A%5B%7B%22expr%22%3A%22%7Bnamespace%3D%5C%22{namespace}%5C%22%2Cjob_name%3D%5C%22{job}%5C%22%7D%22%7D%5D%7D`. Literal braces must be percent-encoded; other `{...}`, non-`http(s)` schemes, a missing host and credentials in the URL fail validation.

**RBAC.** The gate needs `get` on `batch/v1` Jobs, which the base install does not grant. Add the `components/job-gate` component, or bind the same ClusterRole per namespace ([install.md](install.md#validation-jobs)).

### external

Waits for another system (an end-to-end test, a load test, a change approval tool) to post a verdict through the [external gate API](api.md#external-gate-results). It is the only gate type allowed in either phase:

```yaml
gates:
  before:
    - type: checks
    - type: external
      name: change-approval
      timeout: 168h
      reporters: [user:github:1234567]
  after:
    - type: health
    - type: external
      name: e2e
      timeout: 30m
      reporters: [token:ci-e2e]
```

| Report | Verdict | Message |
| --- | --- | --- |
| none yet | `pending` | `waiting for an external result` |
| `pending`, `passed` or `failed` | the same | the report's message, or `reported <status> by <actor>` |
| any, on a rollback without `apply_to_rollbacks: true` | `skipped` | `skipped for rollback` |

- **Timeout** defaults to `24h`, so a tool that never reports cannot hold the queue forever. Give a slow approval a longer one; give an after gate (the new version is already live) a short one.
- **`reporters`** limits who may post (`token:<name>` or `user:<provider>:<subject>`); everyone else gets `403`, admins included. Without it, any caller with the `reporter` role or higher may report on every external gate of every app, so set it on gates that guard production ([authentication.md](authentication.md#roles)).
- **Reports for an after gate** are accepted only while the deployment is `verifying`; earlier posts get `409 gate_not_ready` with `Retry-After: 5`.
- **A final verdict is final.** A report after the gate has a final result gets `409 gate_decided`; a report and a timeout cannot both win. Repeating the same final report answers `200` and writes nothing, so retries are safe.
- On rollbacks the API also refuses reports unless `apply_to_rollbacks: true`.

A typical after-deploy test job:

1. Create a token: `doorstep token create --name ci-e2e --role reporter`, and list `token:ci-e2e` in `reporters`.
2. Start when the `doorstep/<app>/after/e2e` commit status turns `pending`, or poll the deployment API.
3. Optionally post `pending` with progress, then `passed` or `failed` with a link to logs, to `POST /api/v1/apps/<app>/commits/<sha>/gates/e2e`.

### backup

Asks an operator-owned webhook to back the database up before a release is pinned, and holds the deploy until the backup is done. doorstep only sends an HTTP request; whatever takes the backup is yours ([ADR 0015](decisions/0015-migration-aware-releases.md)).

```yaml
gates:
  before:
    - type: checks
    - type: backup
      when: migration          # default; or always
      apply_to_rollbacks: true # default false
      timeout: 45m             # default 30m
      webhook:
        url_env: BLOG_BACKUP_URL   # or url, or url_file
        secret_env: BLOG_BACKUP_SECRET  # required, or secret_file
```

When it runs:

- `when: migration` (default): only for deployments [flagged as containing database migrations](rollback.md#migration-aware-releases); others are `skipped` (`release is not flagged as a database migration`). `when: always`: every deploy.
- Rollbacks: `skipped` unless `apply_to_rollbacks: true`. With it, `when` applies to the rollback's own flag, which a [confirmed rollback across migrations](rollback.md#confirmation) sets.
- It is [deferred](#deferred-gates), so the backup is taken right before the pin, not while CI runs.

**Request.** The gate `POST`s the same JSON on its first call and on every poll, at most every 15 seconds, with a 20 second timeout:

```json
{
  "event": "backup.requested",
  "gate": "backup",
  "requested_at": "2026-11-24T12:00:00Z",
  "deployment": {
    "id": 44, "app": "blog", "environment": "default", "kind": "deploy",
    "commit": {"repository": "example-user/blog", "sha": "0123..."},
    "image": {"repository": "ghcr.io/example-user/blog", "tag": "0123...", "digest": "sha256:..."},
    "migration": true, "migration_reason": "label db-migration on #12 (0123456)"
  }
}
```

| Header | Value |
| --- | --- |
| `Content-Type` | `application/json` |
| `User-Agent` | `doorstep/<version>` |
| `X-Doorstep-Event` | `backup` |
| `Idempotency-Key` | `doorstep-backup-<deployment id>-<gate name>-<requested_at>`; the same on every poll of one request, new when the gate is re-run |
| `X-Doorstep-Signature-256` | `sha256=<hex HMAC-SHA256 of the body>`, as for [notification webhooks](notifications.md) |

**Response.** An optional JSON body `{"status": "running" | "succeeded" | "failed", "message": "...", "reference": "..."}` (first 4 KiB read):

| Answer | Verdict |
| --- | --- |
| body `status: failed` (any HTTP status) | `failed` |
| `202`, or `2xx` with `status: running` | `pending`, polled again |
| any other `2xx` | `passed` |
| `3xx` | `failed` (redirects are not followed) |
| `408`, `425`, `429`, `5xx`, network error, no answer in 20 seconds | `pending`, retried |
| any other `4xx` | `failed` |

No backup within the timeout (default `30m`) means no deploy. A receiver must either answer the final result within 20 seconds, or treat `Idempotency-Key` as the identity of one backup: start it on the first request, answer `202` while it runs, then the final status, without starting a second backup. Verify the signature over the raw body before acting. `message` and `reference` appear in the gate message, so keep secrets out of them.

## Limits

- Messages are cut to 1024 bytes; NUL bytes are removed and invalid UTF-8 replaced.
- Evidence must be a JSON object of at most 64 KiB with no NUL (`\u0000`) in any string. Anything else is an evaluation error.
- Messages and evidence appear in the UI, and messages on GitHub for apps with `source.status_messages: true`. They must never contain secrets.

## Adding a gate type

A gate implements one method and returns only the verdict; the evaluator stamps everything else:

```go
type Gate interface {
	Evaluate(ctx context.Context, req gates.Request) (gates.Evaluation, error)
}
```

It must honour `ctx`. Register the type once with its metrics kind, whether rollbacks skip it, whether it is [deferred](#deferred-gates), and a factory that builds one gate per configured instance:

```go
err := registry.Register(config.GateHealth, gates.Definition{
	Kind: metrics.GateKindArgoCD,
	New:  func(app config.App, g config.Gate) (gates.Gate, error) { ... },
})
```

Then add its registrar to `gateRegistrars()` ([Wiring](#wiring)). An unregistered type or a factory error fails startup, naming the app, phase and gate.

## Observers

An `Observer` (`GateRecorded(ctx, deployment, result) error`) is called after a result is committed, only when its status changed, so polling does not hit the GitHub API on every poll. Observers are best effort: errors are logged at `warn` and never change the verdict.

### GitHub commit statuses

With a GitHub App configured, every gate is published as a commit status on the deployment's app commit, for deploys and rollbacks, for every app whose `source.statuses` is not `false` ([configuration.md](configuration.md#apps)).

| Gate result | Commit status |
| --- | --- |
| context | `doorstep/<app>/<phase>/<gate>`, for example `doorstep/blog/after/health` |
| `pending` | `pending` |
| `passed`, `skipped` | `success` |
| `failed` | `failure` |
| description | `Gate pending`, `Gate passed`, `Gate skipped` or `Gate failed`, prefixed `Rollback #<id>: ` for a rollback; with `source.status_messages: true`, the gate message, cut to 140 characters |
| target URL | `<public url>/deployments/<id>` when [`--public-url`](configuration.md#doorstep-serve) is set |

Commit statuses are visible to everyone who can read the repository. Gate messages can name internal systems, so descriptions are fixed by default; set `source.status_messages: true` only for private repositories or known-safe messages. A new `pending` message that does not change the status is not re-posted.

Delivery never blocks the engine. Only the newest status per context is sent, so an older status never overwrites a newer one. At most 1024 statuses wait; beyond that they are dropped with a `warn`. Each is tried up to four times, honouring `Retry-After` and rate limits. `403`, `404` and a missing or suspended installation are not retried and log `cannot mirror gates to github` at most once per repository per hour with a permission hint ([github-app.md](github-app.md#permissions)); `422` is not retried either. Deliveries are counted in `doorstep_notifications_total{type="github"}` ([metrics.md](metrics.md)). Like notifications, statuses are best effort ([ADR 0006](decisions/0006-notifications-are-best-effort.md)): a crash can lose the last update until the gate's next change. Gate results in doorstep stay authoritative.

The `doorstep/` context prefix is reserved ([ADR 0014](decisions/0014-external-gates-and-commit-status-mirror.md)): intake ignores those statuses when deciding whether a commit is green, and `source.required_checks` may not name them. Otherwise doorstep's own pending `before/checks` status would hold the `checks` gate forever.

## Metrics

`doorstep_gate_evaluation_duration_seconds` ([metrics.md](metrics.md)):

- `gate` is the type's metrics kind (`ci`, `lock`, `schedule`, `argocd`, `soak`, `metrics`, `job`, `external`, `backup`), never the configured name;
- `phase` is the deployment kind (`deploy` or `rollback`), not `before`/`after`;
- one `passed` or `failed` observation when a gate reaches that verdict (a timeout counts as `failed`), measuring from when it started waiting;
- one `error` observation per evaluation error;
- nothing for `pending` polls or `skipped` gates.
