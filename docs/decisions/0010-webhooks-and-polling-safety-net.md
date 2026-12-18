# 0010: Webhooks plus a polling safety net

- Status: Accepted
- Date: 2026-12-05

## Context

doorstep learns about merges and finished CI from GitHub. Webhooks are fast, but many homelabs sit behind NAT, and even reachable installs miss deliveries: GitHub delivers at most once, does not retry failures by itself, gives up after 10 seconds and delivers out of order. doorstep must deploy the green head of each followed branch however it hears about it, run with several replicas, and never act on an unsigned payload.

Intake already makes tracking and enqueueing exactly-once and order-independent: a push is recorded only while it is the branch head, and settling a green commit enqueues it once under row locks. Open questions: how to deduplicate deliveries, what a poll reads, and how replicas share polling.

## Decision

- **Webhooks when configured, polling always.** `POST /webhooks/github` is mounted only when a webhook secret is configured and verifies `X-Hub-Signature-256` over the raw body before anything else. A poller runs on every replica unless `intake.poll_interval` is `0`. Both call the same `intake.Service`.
- **Claim, complete and release for push deliveries.** After the signature check, a `push` delivery inserts its `X-GitHub-Delivery` ID into `webhook_deliveries` and marks it completed after the work. A completed ID is a duplicate, answered `200` without work. A claimed but incomplete ID is answered `409`, unless the claim is older than the handler timeout plus ten seconds (the claimer crashed), in which case it is claimed again. If handling fails, the row is deleted and the response is `500`, so a manual redelivery is processed. Rows are kept seven days. `check_run`, `check_suite` and `status` deliveries are not recorded: re-evaluation is idempotent and costs no GitHub call for untracked commits. Deliveries are handled synchronously, detached from request cancellation, bounded to 25 seconds.
- **Head-only polling with no baseline.** Each cycle reads the head of every distinct followed repository and branch and hands it to intake as a `poll` push unless intake already tracks it (every app on the branch has a non-superseded row for it and no app has another open commit), then re-evaluates open commits not evaluated in the last half interval. A promoted app for which the head is not a candidate, a version different from what `deploy/<app>` carries, counts as already tracking it ([ADR 0025](0025-promoted-apps-deploy-through-forward-only-branches.md)). It does not list commits. The first cycle after an app is added or after downtime deploys the current head once green.
- **A lease elects the polling replica.** A single-row `intake_poll_state` table holds when the next cycle may start. Each replica ticks every `min(interval, 15s)` and runs `UPDATE ... SET next_poll_at = now() + lease WHERE next_poll_at <= now() RETURNING`; only the replica that gets a row polls. The cycle is bounded by `max(interval, 1m)` and the lease covers that plus five seconds. When the cycle ends the holder sets `next_poll_at = now() + interval`, so cycles never overlap and the interval runs from the end of a cycle.

## Options considered

### Delivery deduplication

- **Claim, complete and release (chosen).** One statement before the work stops concurrent duplicates across replicas, and releasing on failure keeps GitHub's redeliver button useful. Separate completion lets a crashed claim expire instead of answering `duplicate` for unprocessed work, and tells a concurrent duplicate (`409`) from a finished one. Since intake is exactly-once anyway, the table only saves GitHub calls, which is why commit status events, most of the traffic, skip it.
- **Record after success.** Never strands a claim, but two replicas receiving a redelivery at once both do the work.
- **No deduplication.** Correct, but every redelivery repeats branch and check reads.

### What to poll

- **Branch head only (chosen).** Intake supersedes everything but the head, so the head is the only commit that can deploy. One call per repository and branch per cycle.
- **List commits since the last seen SHA.** More calls and per-branch state for the same outcome.
- **Skip a head equal to the one this replica last saw.** Wrong: if a webhook moves intake to a newer commit and the webhook for a force-push back is lost, the poller skips the old head and leaves it superseded. Comparing with intake's rows has no such gap.
- **Establish a baseline on first poll.** Would avoid deploying a head already green when an app is added, but without more state a new app and a push missed during downtime look the same, and catching the latter is the point. Converging the pin to the green head is doorstep's purpose.

### Sharing the poll between replicas

- **Lease in Postgres (chosen).** Two short statements, crash-safe (a dead claimer delays polling until its lease expires), database clock only, same pattern as the lock reminder claim.
- **Advisory lock held for the cycle.** Pins a pool connection across GitHub calls and complicates failure handling.
- **Every replica polls.** Correct, but multiplies API calls by the replica count.

## Consequences

- Installs GitHub cannot reach deploy within about one poll interval of CI finishing; reachable installs deploy within seconds and the poller mostly finds nothing.
- Adding an app, or restarting after downtime, deploys the branch head once green even if nobody pushed; a promoted app queues nothing until its Application tracks `deploy/<app>`, and then deploys the head only when it is a candidate. This is documented, not configurable.
- Installation cache eviction from `installation` events is local to the receiving replica; others recover through the one-hour cache and `404`/`403` handling.
- Checking heads against intake's durable state costs two indexed queries per branch per cycle and no GitHub call, plus, for each promoted app whose head intake does not track, one read of `deploy/<app>` per cycle and one memoised compare per new pair of `main` head and promoted `main` commit, and one more read of `deploy/<app>` per interval on every replica's onboarding pass; any replica can run any cycle and a restart costs nothing extra.
- Webhook secrets are read at startup; rotating one needs a restart, as with the App private key.
