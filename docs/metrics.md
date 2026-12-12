# Metrics

Prometheus metrics are served at `/metrics` on the metrics listener (default `:9090`), without authentication; keep that port off public ingress. Counters are per replica, so `sum` them.

```yaml kubernetes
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
```

| Metric | Labels | Meaning |
| --- | --- | --- |
| `doorstep_deployments_started_total` | `app` | deployments started |
| `doorstep_deployment_duration_seconds` | `app`, `outcome` | start to `succeeded`, `failed`, `rolled_back`, `rollback_failed`, `cancelled`, `superseded` or `skipped`; `_count` counts outcomes |
| `doorstep_deployment_retries_total` | `app`, `class` | retries on the same version, `transient` or `unknown` |
| `doorstep_rollbacks_total` | `app`, `reason` | rollbacks queued: `manual`, `gate_failed`, `sync_failed` |
| `doorstep_gate_evaluation_duration_seconds` | `app`, `gate`, `phase`, `result` | gate start to verdict |
| `doorstep_notifications_total` | `type`, `result` | `sent`, `failed`, `dropped`; `type="github"` covers commit statuses and deployments |
| `doorstep_webhook_deliveries_total` | `event`, `result` | GitHub deliveries; rising `unauthorized` means mismatched secrets |
| `doorstep_intake_poll_cycles_total` | `result` | poll cycles run by this replica |
| `doorstep_intake_commits_skipped_total` | `app` | commits skipped as changing nothing deployable |
| `doorstep_migration_detection_failures_total` | `app` | green commits held because migration flags could not be read |
| `doorstep_queue_depth` | | queued deployments, from the database; use `max` across replicas |
| `doorstep_queue_depth_errors_total` | | scrapes that could not read the queue depth |
| `doorstep_github_rate_limit_remaining` | `installation`, `resource` | requests left in the GitHub App installation's rate limit, from the last response this replica got |
| `doorstep_github_rate_limit_limit` | `installation`, `resource` | the installation's requests per window |
| `doorstep_github_rate_limit_reset_timestamp_seconds` | `installation`, `resource` | Unix time the window resets |
| `doorstep_build_info` | `version`, `commit`, `go_version` | always 1 |

`gate` is the gate kind, not its configured name: `ci`, `lock`, `schedule`, `argocd` (`health`), `soak`, `metrics` (`prometheus`), `job`, `external`, `backup`. `phase` is `deploy` or `rollback`, and `result` is `passed`, `failed` or `error`.

Useful alerts:

```promql
sum by (app) (increase(doorstep_deployment_duration_seconds_count{outcome=~"failed|rollback_failed"}[1h])) > 0
increase(doorstep_migration_detection_failures_total[15m]) > 0
sum by (type) (increase(doorstep_notifications_total{result=~"failed|dropped"}[30m])) > 0
max(doorstep_queue_depth) > 10
min by (installation) (doorstep_github_rate_limit_remaining{resource="core"} / doorstep_github_rate_limit_limit{resource="core"}) < 0.1
```

The GitHub rate limit gauges are per installation, so take the `min` across replicas. Below a tenth of the limit doorstep is close to having to wait for the window's reset before it reads or writes GitHub again ([operating.md](operating.md#github-rate-limit)); a quiet installation should sit near its limit.
