# Metrics

doorstep exposes Prometheus metrics at `GET /metrics`: unauthenticated, at most 4 concurrent scrapes, each cut off after 10 s.

## Enabling and scraping

`/metrics` is served on a dedicated listener: `--metrics-listen-addr` / `DOORSTEP_METRICS_LISTEN_ADDR` / `server.metrics_listen_addr`, default `:9090`, which must differ from `--listen-addr`. It also answers `/healthz` and `/readyz`.

Metrics name apps and builds and have no authentication, so keep this port off the public ingress that receives GitHub webhooks. To serve `/metrics` on the main listener instead, set the address to empty (`--metrics-listen-addr=""`); do that only if the main listener is not internet-facing.

The JSON API ([api.md](api.md)) is served only on the main listener, behind authentication. `/metrics`, `/healthz` and `/readyz` are never behind authentication, so a scraper or probe that sends an `Authorization` header still gets an answer.

```yaml
scrape_configs:
  - job_name: doorstep
    static_configs:
      - targets: ["doorstep.doorstep.svc:9090"]
```

With the Prometheus Operator (the Service needs a port named `metrics`):

```yaml
apiVersion: monitoring.coreos.com/v1
kind: ServiceMonitor
metadata:
  name: doorstep
spec:
  selector:
    matchLabels:
      app.kubernetes.io/name: doorstep
  endpoints:
    - port: metrics
      path: /metrics
      interval: 30s
```

## Metrics

Every configured app's labelled series, and every notification, webhook and poll-cycle series, start at zero, so `rate()` and `increase()` see the first event. The exception is gate series with `gate="external"`: they appear only at the first external gate evaluation.

| Metric | Type | Labels | Meaning |
| --- | --- | --- | --- |
| `doorstep_deployments_started_total` | counter | `app` | deployments that started (`queued → resolving`) |
| `doorstep_deployment_duration_seconds` | histogram | `app`, `outcome` | start to final outcome, once per deployment however many retries; `_count` is finished deployments per outcome. Deployments that never started are observed as zero |
| `doorstep_deployment_retries_total` | counter | `app`, `class` | retries of the same version, by verdict (`transient` or `unknown`). Many `transient` retries point at flaky nodes or a slow registry |
| `doorstep_rollbacks_total` | counter | `app`, `reason` | rollbacks queued: `manual`, or `gate_failed`/`sync_failed` for [automatic rollbacks](rollback.md#automatic-rollbacks). Withheld automatic rollbacks are not counted |
| `doorstep_gate_evaluation_duration_seconds` | histogram | `app`, `gate`, `phase`, `result` | gate start to verdict, or the duration of a failed call (see [Labels](#labels)) |
| `doorstep_notifications_total` | counter | `type`, `result` | `sent`, `failed` (every attempt failed, or permanent), `dropped` (queue full or shutting down) ([notifications.md](notifications.md#delivery)) |
| `doorstep_webhook_deliveries_total` | counter | `event`, `result` | GitHub webhook deliveries. A rising `unauthorized` usually means mismatched webhook secrets ([github-app.md](github-app.md#webhooks)) |
| `doorstep_intake_poll_cycles_total` | counter | `result` | poll cycles this replica ran; sum across replicas ([github-app.md](github-app.md#polling)) |
| `doorstep_migration_detection_failures_total` | counter | `app` | green commits not queued because migration flags could not be read. A steady rise means the app's deploys are stuck, usually for a missing *Pull requests: read* permission ([rollback.md](rollback.md#detection)) |
| `doorstep_intake_commits_skipped_total` | counter | `app` | green commits skipped because every file changed since the app's current deployment matches its ignore paths ([configuration.md](configuration.md#commits-that-change-nothing-deployable)) |
| `doorstep_queue_depth` | gauge | none | queued, unleased deployments across all apps, read at scrape time (2 s timeout); omitted, not zero, if the database cannot be read ([queue.md](queue.md#observability)) |
| `doorstep_queue_depth_errors_total` | counter | none | scrapes where the queue depth could not be read |
| `doorstep_build_info` | gauge | `version`, `commit`, `go_version` | always 1 |
| `go_*`, `process_*` | various | | Go runtime and process collectors (`process_*` on Linux) |

### Labels

`app` is the configured app name. `gate` is the gate kind, not the configured gate name. There are no labels for environment, repository, commit, digest, deployment ID or error text, so series stay bounded. Values outside these sets are recorded as `unknown` (`other` for `event`).

| Label | Values |
| --- | --- |
| `outcome` | `succeeded`, `failed` (nothing to roll back), `rolled_back`, `rollback_failed`, `cancelled`, `superseded`, `unknown` |
| `reason` | `gate_failed`, `sync_failed`, `manual`, `unknown` |
| `class` | `transient`, `version`, `configuration`, `unknown` |
| `phase` | `deploy`, `rollback`, `unknown` |
| `gate` | `ci` (`checks`), `lock`, `schedule`, `argocd` (`health`), `soak`, `metrics` (`prometheus`), `job`, `external`, `backup`, `manual` (reserved; no gate type uses it), `unknown` |
| `result` | gates: `passed`, `failed`, `error` (could not be evaluated); notifications: `sent`, `failed`, `dropped`; webhooks: `processed`, `ignored`, `duplicate`, `in_progress`, `rejected`, `unauthorized`, `failed`; poll cycles: `succeeded`, `failed`; all: `unknown` |
| `event` | `push`, `check_run`, `check_suite`, `status`, `installation`, `installation_repositories`, `ping`, `other` |
| `type` | `slack`, `webhook`, `github` (deployment statuses and gate commit statuses), `unknown` |

A gate records one `passed` or `failed` observation when it reaches a verdict (a timeout is a `failed` of about the timeout), and one `error` each time it cannot be evaluated. Pending polls and gates skipped for rollbacks record nothing ([gates.md](gates.md#metrics)).

Webhook results: `ignored` is an event or ref doorstep does not act on, `duplicate` a push already handled, `in_progress` (`409`) a push another request is handling, `rejected` a `400` or `413`, `unauthorized` a bad signature, `failed` a `500`.

### Histogram buckets

| Metric | Buckets (seconds) |
| --- | --- |
| `doorstep_deployment_duration_seconds` | 5, 10, 30, 60, 120, 300, 600, 900, 1800, 3600 |
| `doorstep_gate_evaluation_duration_seconds` | 0.1, 0.5, 1, 5, 15, 60, 300, 900, 1800 |

## Several replicas

Counters and histograms are per process: `sum` them. Queue depth comes from the shared database: use `max(doorstep_queue_depth)`.

## PromQL examples

Failure ratio per app over a day:

```promql
sum by (app) (increase(doorstep_deployment_duration_seconds_count{outcome=~"failed|rolled_back|rollback_failed"}[1d]))
/
sum by (app) (increase(doorstep_deployment_duration_seconds_count[1d]))
```

p95 deployment duration:

```promql
histogram_quantile(0.95, sum by (app, le) (rate(doorstep_deployment_duration_seconds_bucket{outcome="succeeded"}[1d])))
```

Rollbacks per app and reason in a week:

```promql
sum by (app, reason) (increase(doorstep_rollbacks_total[7d]))
```

Apps that needed retries in a day:

```promql
sum by (app, class) (increase(doorstep_deployment_retries_total[1d])) > 0
```

Notifications not getting through (a `github` failure is usually a missing *Deployments* or *Commit statuses* permission; the logs name the repository):

```promql
sum by (type) (increase(doorstep_notifications_total{result=~"failed|dropped"}[30m])) > 0
```

Queue alerts:

```promql
max(doorstep_queue_depth) > 10
absent(doorstep_queue_depth)
```
