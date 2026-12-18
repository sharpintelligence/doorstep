# 0006: Notifications are best effort

- Status: Accepted
- Date: 2026-12-08

## Context

doorstep notifies Slack and generic webhooks about deploys, rollbacks and locks, and mirrors deployments as GitHub deployment statuses. These targets are outside doorstep's control: a Slack outage, a slow webhook or an App without the *Deployments* permission must never hold up or fail a deploy. Postgres already records every transition durably. The question is how strongly delivery itself is guaranteed, which decides whether it needs a schema, a claimer and deduplication, and the shape of the engine's `Notifier` port.

## Decision

Delivery is in memory and best effort.

- The engine calls `Notify(ctx, core.Notification)`, which returns no error. `notify.Dispatcher` validates, routes and enqueues without network I/O, then returns.
- Each target has its own bounded queue (64) and one worker, keeping order per target and isolating slow targets. A full queue drops the new notification, logs a warning and counts it.
- Each delivery is retried a bounded number of times (4 attempts, 10 seconds each, 1/2/4 second backoff with jitter, `Retry-After` up to 30 seconds), so one delivery takes about a minute at most.
- On shutdown the dispatcher stops intake, drains until the shutdown timeout and drops the rest.
- Outcomes are logged and counted in `doorstep_notifications_total{type, result}`, so losses can be alerted on.
- No notification table. The one exception is the final status of a GitHub deployment, which otherwise stays `queued` or `in_progress` on the commit and the *Environments* page for good: a deployment's `github_reported_at` is set once its final status was accepted, or refused in a way a retry cannot change. At startup and every 5 minutes, each replica reads deployments that ended between 2 minutes and 7 days ago without it (at most 50), finds their GitHub deployment without creating one, and posts the final status when the newest status there is not final yet. A late `success` is posted as `inactive`, without `auto_inactive`, when a later deployment of the app has succeeded since, so an older deployment never shows as the active one.

## Options considered

### In memory, best effort (chosen)

No schema, claimer or deduplication, and the port cannot fail. Cost: notifications queued in a crashing process, or beyond the shutdown deadline, are lost; history still has the transition and the metric shows the loss.

### Durable outbox in Postgres

A `notifications` table written with each transition and delivered by a leased claimer gives at-least-once delivery, but needs a migration, a claim loop, per-row retry state, receiver-side deduplication and pruning. Too much machinery for advisory messages and a rare crash.

### Only the in-memory retries for GitHub deployment statuses

Keeps GitHub reporting stateless, but a GitHub outage longer than a minute, or a restart, leaves a deployment that ended shown as running indefinitely. Rejected for the final status; earlier statuses are superseded by it and stay best effort.

### Synchronous delivery in the engine

Simplest, but a slow or failing target would stretch or fail deploy steps, contradicting the rule that notifications never affect deploys.

## Consequences

- Receivers may miss a notification after a crash and must not treat notifications as the system of record; the API and history are.
- With several replicas, each sends notifications for the deployments it works on; order is guaranteed only per target within one process.
- GitHub deployment reporting finds or creates by commit, environment and payload, so it survives restarts without stored IDs; only whether the final status reached GitHub is stored. The sweep costs up to two GitHub reads per unreported deployment, and replicas sweeping at once can post the same final status twice, which GitHub shows as a repeated status.
