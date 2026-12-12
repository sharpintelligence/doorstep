# 0003: Queue batching and urgent deploys

- Status: Accepted
- Date: 2026-12-11

## Context

Deploys of one app run one at a time. A burst of merges should collapse into one deploy rather than many that each wait for Argo CD and soak, but one deploy should not carry an unbounded change set. Operators also need to ship a hotfix ahead of routine work. Several apps may share one Argo CD Application (the images of one Helm chart, such as kube-prometheus-stack), and Argo CD reports sync and health only for the whole Application, so a deploy of one app running beside a deploy of another would see the other's failure as its own and, with automatic rollback ([ADR 0020](0020-automatic-rollback.md)), roll back a version that was not at fault. A failed deploy that stays pinned leaves the Application unhealthy after it finishes, so the next deploy of another app in the group would fail the same way. The engine, intake and UI build on these rules.

## Decision

1. **Batching happens at claim time.** Claiming a `queued` deploy takes the first `max_batch` queued deploys of the app at the head's priority, by deployment id. The newest commit runs; the rest become `superseded` (with `superseded_by_id`, `finished_at`, an event, and their queue entries deleted) in the same transaction. `max_batch` is per app, default 10, range 1 to 100; 1 disables batching within a priority. Commit order is first-enqueue order (lowest deployment id for that SHA), so a redeploy of an older commit keeps its place.
2. **Urgent is a priority.** Priorities are `normal` (0), `urgent` (100) and `rollback` (200). A claimed urgent deploy also supersedes every queued lower-priority deploy of the app with a lower id whose commit was first seen before the urgent commit, not bounded by `max_batch` (so `max_batch: 1` does not disable it). Newer deploys and newer commits stay queued.
3. **One rule:** batch within the head's priority, then supersede older lower-priority deploys. Nothing supersedes a commit first seen after the winner's. Rollbacks never batch, are never superseded and never supersede. `superseded` means only this queue replacement; a queued deploy that turns out to change nothing deployable ends as `skipped` instead ([ADR 0024](0024-skip-commits-that-change-nothing-deployable.md)).
4. **No preemption.** An active deployment outranks queued entries of its app, even after its lease expires. Urgent means next, not now.
5. **Enqueue is idempotent per app and commit.** A request for a commit that already has a queued or in-flight deploy returns it; an urgent request raises a queued one to urgent.
6. **Apps that share an Application start one at a time.** Apps with the same Argo CD namespace and Application name form a group, derived from configuration. A claim does not start a queued deploy while another app of the group has a deployment in flight, a leased queue entry, or a queued rollback that is available to claim and outranks it (rollbacks of the group run oldest first). In flight includes `staging` ([ADR 0027](0027-ephemeral-staging-before-the-prod-pin.md)): a staging run does not touch the shared Application, but it is followed by a pin into it, and letting a peer start meanwhile would put that pin beside the peer's deploy. A deployment a freeze holds in `staging` before its pin (its `staging-lock` gate pending) does not hold the group, for the same reason as a gated rollback: the freeze may last for hours, and nothing of it runs meanwhile. It re-acquires the group on its way to `pinning`: the move from `staging` to `pinning` takes the same advisory lock and runs the same check as a claim, with the deployment's queue priority, and while another app of the group holds the Application the `staging-lock` gate stays pending with the reason `waiting for <app> deployment <id>, which shares Argo CD Application <application>`. The pin step of an app that stages then runs the unhealthy-Application check below before the pin is written, so a deploy held for hours re-reads the Application's health once it is released, and a retry of the step repeats the check, rather than pinning into an Application a peer left unhealthy while it waited. A promoted app may not share its Application with any other app, since the Application tracks `deploy/<app>` for every source ([ADR 0025](0025-promoted-apps-deploy-through-forward-only-branches.md)); configuration validation refuses it. A rollback a before gate is holding (`apply_to_rollbacks`) is not available and does not hold the group, since the gate may stay closed for hours. A claim takes a transaction-scoped advisory lock keyed on the Application's namespace and name before that check, so two replicas cannot start two of its apps at once, even while they run different configurations during a rolling update. A deployment already in flight always resumes, so the rule cannot wedge two deploys that were in flight together before the apps were grouped. Queues, batching, priorities and gates stay per app; a deploy held in `queued` by a before gate does not hold the group. Nor does a deploy start into an Application another app left unhealthy: once its before gates pass, a deploy (not a rollback) of an app in a group checks, for each app in the group, the deployment that most recently entered `syncing`. If that deployment of another app failed, or was cancelled (a cancelled deploy keeps its pin), and the Application is degraded, missing or suspended, the deploy fails before it resolves or pins (a staged deploy runs the check again before its pin is written), with the reason `Argo CD Application already <health> (last failure: app <app>, deployment <id>)`. Nothing was pinned, so it is not eligible for automatic rollback. A progressing or unknown Application lets the deploy go ahead, since those states are often brief and a deploy already waits up to its sync timeout for healthy. The check does not apply when the app's own latest pinned deployment also failed or was cancelled, so the failed app's fix goes ahead, and rollbacks are never checked, so the failed app's rollback goes ahead. A healthy Application lets every deploy through, whatever the history.
7. **A promoted app can wait for other apps' promotions of the same merge.** With `promote.after`, a claim does not start a queued deploy of a promoted app while an app it names has a promotion of the same commit queued, in flight or not yet queued by intake, following supersession; the check runs on the deployment that would run after batching, and a held app is skipped like a frozen one. Only the dependent waits, so the rule cannot wedge the named app. What the dependent does once the named promotion ends, the timeout and manual deploys are in [ADR 0025](0025-promoted-apps-deploy-through-forward-only-branches.md#promotion-order-across-apps).

## Options considered

### Batch at enqueue

Keeps the queue short, but the bound would be meaningless (with five queued and a limit of three, nothing decides that `c3` then `c5` run) without extra window state. Claim time is the only point where "the next deploy" is defined. Rejected.

### Urgent bounded by `max_batch`

One bound, but a hotfix `c5` that jumped `c1`…`c4` with a limit of one would be followed by a deploy of `c4`, reverting the hotfix. Urgent is an explicit override that already ships everything up to its commit. Rejected.

### Urgent preempts in-flight work

Saves a few minutes, but the cancelled deploy may already have pinned, leaving git and the cluster mid-change, and the one-active-deployment index rejects the new one until the old is terminal. Rejected; rollbacks take over by having the engine make the failing deployment terminal first ([ADR 0002](0002-rollback-is-a-new-deployment.md)).

### Rejecting apps that share an Application at config load

Simplest and safe, but one app is one image, so a chart with several images (kube-prometheus-stack) could not be deployed through doorstep at all. A warning would leave the misattribution in place. Rejected for serialising the group.

### Serialising by a group key stored in Postgres

A column on `apps` would let the claim query exclude busy groups in one statement, but needs a migration and keeping the column in step with configuration on every start. The group is derived from configuration in each replica and checked after the head is picked, as freezes and leases already are. Rejected.

### Holding a deploy in `queued` while the Application is unhealthy

Would deploy the innocent app on its own once the failed app is rolled back or fixed, but the deploy would sit in `queued` with no failure to show why, for as long as nobody acts. A failed deploy names the app to fix in its reason and its notification, and the operator deploys again after the fix. Rejected.

### Refusing on every status other than healthy

Also catches an Application still progressing after a failed deploy, but turns a pod restart, a scale-up or Argo CD reassessing health into a hard failure that needs a manual redeploy, where the same moment without a pinned failure in the group would have been tolerated. Requeueing with a delay on those statuses would avoid the failure but adds a bounded wait to the admit step. Rejected for letting the deploy proceed; it then fails or succeeds on its own sync and health checks.

### Ignoring which app failed

Refusing every deploy into an unhealthy Application is simpler, but it would also refuse the failed app's own fix, leaving only a rollback, and would block deploys for health problems doorstep did not cause. Rejected.

### Ancestry-aware batching

Asking GitHub whether one commit contains another would be exact for out-of-order merges, but the queue has no GitHub access and the round trip would sit on the claim path. Enqueue order is close enough for merges to one branch. Rejected.

## Consequences

- A merge burst produces at most one deploy per `max_batch` commits, and the newest commit always deploys eventually.
- Superseded deploys are terminal and visible in history with the deployment that replaced them.
- An urgent deploy ships everything older than it; to skip work in between, cancel it.
- An urgent redeploy of an older commit runs first and leaves newer queued commits to run after it, so the newest commit is never dropped.
- Batching adds a window select and a supersede update to the claim transaction, on rows of one already-locked app. Every deployment transition locks its app's row first too, so a worker that ends a deployment after its lease expired waits for a claim superseding it, or the claim skips the app, instead of the two deadlocking. Holding the app row, the transition then checks the worker's lease ([ADR 0012](0012-deployment-engine.md), decision 2), so a worker whose lease expired cannot end a deployment another worker has claimed since.
- Apps that share an Application deploy strictly one after another; a busy group delays its other apps' deploys by one sync and soak each, and a rollback in the group goes first.
- A peer may start while a rollback waits for its before gate; the rollback then waits for that deploy to finish.
- A peer may also start while a freeze holds a deploy in `staging`; once the freeze lifts, the held deploy waits for that peer before it pins. A held deploy has no place in line among the group's queued deploys, so a busy group can keep it waiting after the freeze until a moment when no peer is in flight.
- A replica whose configuration does not yet list an app as part of the Application cannot hold that app back; the lock on the Application only orders replicas that agree the apps share it.
- After a deploy of one app fails and stays pinned, deploys of the other apps in the group fail at once, without pinning or rolling back, until that app is rolled back or fixed or the Application stops being degraded, missing or suspended; they must then be deployed again. A deploy of an app that has a pinned failure of its own is let through, so two apps with pinned failures can each be fixed.
- A deploy that starts while the Application is progressing after another app's failure can still fail and, with automatic rollback, roll back without cause, as before this check.
- An app whose own pinned deployment failed or was cancelled is not checked, however old that failure, so it can deploy into an Application another app has degraded since.
- Starting a deploy in a group with a pinned failure costs one Postgres query and one read of the Application; a group without one costs only the query.
- Accepted risk: a commit doorstep has never seen that is enqueued out of order (a late webhook for an older commit) is treated as newer. Intake enqueues in merge order, so this needs out-of-order webhook delivery.
