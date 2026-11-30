# 0013: Prometheus query gate

- Status: Accepted
- Date: 2026-11-24

## Context

The `health` and `soak` gates only see what Argo CD reports. A release can be synced and healthy yet serve more errors or slower responses than the one it replaced. doorstep needs an after gate that reads application metrics and fails the deploy (and so rolls it back, where enabled) when they get worse.

The configuration keys enter every file that uses the gate, the pass/fail semantics decide when a good release is wrongly rolled back, and the client decides which dependencies sit on the engine path and where credentials go. Constraints: gates see only their own previous result, state lives in evidence, several replicas may evaluate the same gate, the evaluator gives a gate call 30 seconds, and secrets are never inline.

## Decision

- **A `prometheus` gate type**, after phase only, metrics kind `metrics`, skipped on rollbacks (the digest already passed, and a metric failing during a rollback has no good outcome, as with `soak`). It is registered by its own `gates.RegisterPrometheus` call over a `MetricsQuerier` port, separate from `RegisterBuiltins`.
- **Servers are a top-level named list**, `prometheus: [{name, url, bearer_token_env | bearer_token_file | username + password_env | password_file, allow_http_auth}]`; a gate names one with `server`, which may be omitted when exactly one is configured. Credentials are bound to their server's URL, read on every request and checked at startup like other secret references. Redirects are not followed. Credentials over plain `http` to a non-loopback host are rejected unless `allow_http_auth: true`.
- **Count-based sampling with probe vocabulary.** At most one instant-query sample per `interval` (default `1m`, `10s` to `1h`) after `initial_delay` (default `0s`, at most `24h`). Passes after `success_threshold` (default `5`) consecutive successes, fails after `failure_threshold` (default `3`) consecutive failures; each streak resets the other. Default timeout is `initial_delay` + `success_threshold` × `interval` + `10m`; a timeout that could never pass is rejected at load. The range selector in the query sets what each sample measures.
- **A sample succeeds when every configured comparison holds**: `condition` (`"<op> <number>"`) and `baseline`. At least one is required.
- **The baseline is one fixed number**: the mean of the same query over [*anchor* − `window`, *anchor*] at step `interval`, where *anchor* is the deployment's start (creation as fallback), computed once and stored in evidence. A sample passes when within *baseline* ± \|*baseline*\| × `ratio` ± `absolute` in the configured `direction` (`increase`, the default, means higher is worse). An empty baseline is skipped and reported (`baseline.no_data: ignore`, default) or fails the gate (`fail`).
- **No data and errors never pass.** An empty result or NaN is no data: by default it counts neither way and the timeout bounds the wait; `no_data: fail` counts it as a failure. A query Prometheus rejects as `bad_data` (`400` or `422`) fails the gate at once. Other network errors, error responses and wrong result shapes (anything but a scalar or one series) leave the gate `pending` with the reason and the attempt time, so the interval throttle still applies; they count neither way, and an outage that outlasts the timeout fails the gate.
- **All state is in evidence**, carried only from a `pending` previous result: start time, last attempt, streaks, the baseline and the last 10 samples (values as strings, since JSON cannot hold NaN or infinities). A SHA-256 of the full query detects a changed query, since the stored query is cut to 1024 bytes. Times allow 5 seconds of clock skew between replicas.
- **A hand-written standard library client**, `internal/promquery`: `POST` form requests to `/api/v1/query` and `/api/v1/query_range`, 10 second timeout per request, 1 MiB response limit, typed API errors. No PromQL parsing; configuration checks only size and encoding.
- **No database migration.**

## Options considered

### Time-window semantics ("good for 5 minutes")

Natural, but ambiguous when Prometheus is down for part of the window. Counting samples makes every counted success a real reading and is deterministic. Kubernetes probes already taught `success_threshold` and `failure_threshold`.

### Fixed thresholds only

An error rate fine for one app is an outage for another, and users would hard-code today's level. A pre-deploy baseline answers "did this release make it worse?" without tuning. Thresholds remain and combine with the baseline as a ceiling.

### An `offset` baseline

Needs no extra query, but the comparison point moves: after an hour the baseline includes post-deploy data, and seasonality makes one offset wrong for another. One averaged range query before the deploy is fixed for the deployment and costs one request.

### Ratio-only margins

`baseline × 1.2` is zero when the baseline is zero, so the first error after a clean period fails the deploy. An `absolute` margin fixes that.

### A `pass` option for no data

A misspelt metric would pass every deploy forever. `or vector(0)` in PromQL states that intent explicitly.

### Per-series evaluation

Needs label matching between baseline and samples and rules for series that appear or vanish. Requiring one series, aggregated in PromQL, keeps one rule and makes intent visible in the query.

### Returning Go errors for Prometheus failures

The evaluator's error path keeps the previous evidence, so the attempt time would not be recorded and a down Prometheus would be queried on every poll by every replica. Recording a `pending` result with the reason gives the same outcome with a durable throttle. Cost: these failures are not `error` observations in the gate duration metric.

### `prometheus/client_golang/api` or the PromQL parser

The API client pulls `prometheus/common` into the engine path for two endpoints; validating PromQL needs `prometheus/prometheus`, a very large module. A bad query fails the gate at once with Prometheus's own message.

### Per-gate URLs

Shorter for one app, but credentials would travel with whatever URL a gate names. Named servers bind each credential to one URL.

## Consequences

- Operators can roll back on error rates, latency or any metric they collect, with no new tables or dependencies.
- The gate is only as good as its query. A syntax error fails, and so rolls back, the first deploy that uses it. A query returning no data waits until its timeout; one returning several series stays pending with a message to aggregate it.
- A first deployment of a new app has no baseline; by default it is checked against the condition only and says so.
- Not supported: `X-Scope-OrgID` and other custom headers, a CA file or mutual TLS, before-phase use, a baseline offset, a variance-aware baseline, per-series evaluation and query templating. Each could be added without changing existing keys.
- Prometheus failures appear in gate results and the UI, not as evaluation errors in metrics.
