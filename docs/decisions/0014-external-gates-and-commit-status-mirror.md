# 0014: External gates and the commit status mirror

- Status: Accepted
- Date: 2026-12-09

## Context

Two needs extend the gate system ([gates.md](../gates.md)):

- Tools outside doorstep (an end-to-end test job, a load test, a change approval system) must be able to decide a gate. They know the repository and commit, not doorstep's internals, and authenticate with an API token.
- GitHub should show deploy state next to CI: every gate result as a commit status on the deployed commit.

Constraints: the evaluator is the only writer of `gate_results` and its results are sticky ([ADR 0001](0001-go-and-core-design.md), [ADR 0011](0011-built-in-gates-and-deploy-schedules.md)); roles are one ordered list checked by one comparison ([ADR 0007](0007-authentication-and-roles.md)); audited actions write their audit row in the action's transaction; GitHub reporting is best effort and never holds a deploy ([ADR 0006](0006-notifications-are-best-effort.md)).

## Decision

1. **Reports, not results.** A posted result is stored in `gate_reports`, one row per deployment and gate, written only by the API. Gate type `external` reads that row through a port and returns it as its verdict; the evaluator stays the only writer of verdicts in `gate_results`, and ending a deployment only marks its gates still pending as `not_evaluated`. A `pending` report may be replaced; a `passed` or `failed` report is final, so the same verdict again is an idempotent success and a different one is a conflict, as is any report for a gate whose result is already final. The report and its `gate.report` audit row are one transaction; identical retries write nothing.
2. **A `reporter` role** between `viewer` and `deployer`. Posting needs `reporter`, so a CI token can post results but not roll back, freeze or cancel. Deployers and admins can post too, as an audited manual override for a stuck gate. A gate may narrow this with a `reporters` allowlist of actors (`token:<name>`, `user:<provider>:<subject>`), checked for every caller including admins; others get `403`.
3. **Two endpoints over one service.** `POST /api/v1/deployments/{id}/gates/{gate}`, by the deployment's global id ([ADR 0005](0005-pin-commits-and-trailers.md)), is canonical; `POST /api/v1/apps/{app}/commits/{sha}/gates/{gate}` resolves the newest unfinished deployment of the app whose own commit is `sha`. The gate must be an `external` gate of the deployment's app, the deployment unfinished, a rollback only when the gate sets `apply_to_rollbacks`, an after gate only while the deployment is `verifying`, and a staging gate ([ADR 0027](0027-ephemeral-staging-before-the-prod-pin.md)) only while the deployment is `staging`, so no verdict is recorded before the staging environment exists.
4. **A latest-wins, best-effort mirror.** `notify.GateStatuses` observes gates and posts `doorstep/<app>/<phase>/<gate>` commit statuses. It keeps only the latest desired status per repository, commit and context, queues each key once (at most 1024 keys) and delivers in order from one worker with the notification retry policy. No durable outbox: a gate result only records when GitHub accepted its current status or refused it (`posted_at`, `post_outcome`), so the statuses of deployments that ended in the last 7 days and never reached GitHub are posted by a settle pass that runs at startup and every five minutes on each replica, on the timer of the GitHub deployment final-status sweep ([ADR 0006](0006-notifications-are-best-effort.md)). The pass posts the verdict (`passed`, `failed`, `skipped`) of every finished gate, whatever the deployment's outcome, and `error` for every gate left pending or `not_evaluated` by a deployment that stopped short; a gate that a later deployment of the same app on the same commit also ran is left to that deployment. A refusal is a `422` (a status GitHub cannot take) or no access (`403`, `404`, the App not installed or suspended): retrying every verdict of an app the App cannot post to would spend the installation's rate limit on every pass and keep other deployments out of it, so once access is fixed a gate of a running deployment is posted at its next change and later deployments post as usual, while statuses of deployments that had already ended are not posted. Verdicts of deployments that had ended before the pass covered them count as posted, so an upgrade does not re-post a week of statuses that most likely reached GitHub. The pass only updates `gate_results` rows of deployments already in a final state, so it takes no deployment or queue lock and needs no lease, and posts are idempotent per key. The pass is best effort like the mirror: a gate whose post keeps failing transiently is retried every pass until it ages out, and each pass reads at most 50 deployments, newest first, so enough such deployments can delay older ones; a status delivered while a pass runs may be posted once more. A status the pass queues never replaces one still queued for a later deployment of the same commit. Statuses the pass queues share the one worker with live statuses, so after an outage live statuses of running deployments can wait behind the pass's backlog; the queue's bound of 1024 keys and one entry per key cap that delay. Descriptions are fixed per state (`Gate passed`, `Gate failed`, ...) so gate messages, which can name internal hosts, never reach a public repository; `source.status_messages: true` opts an app into posting the message. A rollback's descriptions start with `Rollback #<number>: `, and each status links to the deployment's page by its per-app number.
5. **A reserved context prefix.** Statuses whose context starts with `doorstep/` belong to doorstep. Intake ignores them when deciding whether a commit is green, the `status` webhook ignores them, and `source.required_checks` may not name them.
6. **Reports and timeouts are serialised.** Saving a report locks the gate result row; recording a final result refuses a verdict that contradicts a final report. A `200` for a final report always becomes the gate's verdict.
7. **External gates time out after a day by default**, so a tool that never reports cannot hold a deployment and its queue forever; longer approvals set their own `timeout`.

## Options considered

### Writing `gate_results` from the API

Simplest, but races with the evaluator (which upserts its pending candidate over the verdict), bypasses observers and metrics so the commit status never changes, and `Reevaluate` would clobber it. A report table keeps the gate a pure, idempotent read, so restarts, sticky results, timeouts, events, metrics and the mirror work unchanged. Cost: a verdict takes effect on the engine's next poll, a few seconds later.

### Token scopes instead of a role

A per-token scope (`gates:report`) adds a column, CLI flags and a second authorisation concept for little benefit at homelab scale, and sessions would need a separate answer. A role needs no change to tokens or principals and works for tokens and sessions alike; the per-gate `reporters` allowlist scopes it to specific gates without a schema change.

### Durable outbox for commit statuses

Survives crashes, but statuses are a view of state doorstep already records, and the next gate change rewrites the status. As with notifications, too much machinery for a rare crash.

### A queue of every status change

Keeps every intermediate state but lets a slow GitHub build a backlog, and a dropped or reordered delivery could leave `pending` on top of `success`. Coalescing to the latest status per context bounds memory and makes the final state the one GitHub shows.

### Retrying statuses refused for no access

Keeping a `403` or `404` (or a missing or suspended installation) unposted, so every pass retries it, would post a repository's statuses once access is fixed. With verdicts in scope every deployment of an app whose repository lacks the permission stays eligible for 7 days: at 50 deployments a pass and several gates each, thousands of requests an hour per replica on the installation's rate limit, which intake also uses, and those deployments keep the ones an outage affected out of the pass. Rejected.

Skipping a repository for an hour after a `403` or `404`, until a later success, keeps the promise without the cost but needs per-replica state shared by the delivery worker and the pass, and the skip has to reach the query, or the skipped deployments still fill the 50. Rejected as more moving parts to recover statuses of a repository that showed none anyway.

A separate `no_access` outcome retried hourly on its own budget needs a new value under the `post_outcome` constraint, which the previous release must tolerate ([ADR 0023](0023-one-release-schema-compatibility.md)), a second query, budget and cadence. Rejected as the most machinery.

### Not reserving the prefix

With `required_checks` empty (every status must pass), doorstep's own pending `doorstep/<app>/before/checks` status would hold the `checks` gate forever, and a failed after-deploy status would block retries and every other app tracking the commit. The default must be correct, so the prefix is reserved.

## Consequences

- External tools can hold or fail a deployment with a token that can do nothing else, and every change is audited.
- An external gate holds its deployment for at most its timeout, `24h` unless set; a long approval sets a longer one, and an after gate should set a short one because the new version is already live.
- Without `reporters`, any `reporter` token can decide every external gate of every app; list reporters on gates that guard production.
- The mirror needs *Commit statuses: Read and write* on application repositories; repositories that cannot grant it opt out with `source.statuses: false`. Missing permissions are logged once per repository per hour and never affect deploys. Statuses refused while the permission was missing are not posted after it is granted.
- A crash or a GitHub outage can hold back a gate's latest status until it next changes or its deployment ends and the settle pass posts it; one older than 7 days, or refused, stays as it is. doorstep's gate results stay authoritative.
- Any integration posting statuses under `doorstep/` is ignored by intake.
