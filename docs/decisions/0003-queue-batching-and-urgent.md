# 0003: Queue batching and urgent deploys

- Status: Accepted
- Date: 2026-11-30

## Context

Deploys of one app run one at a time. A burst of merges should collapse into one deploy rather than many that each wait for Argo CD and soak, but one deploy should not carry an unbounded change set. Operators also need to ship a hotfix ahead of routine work. The engine, intake and UI build on these rules.

## Decision

1. **Batching happens at claim time.** Claiming a `queued` deploy takes the first `max_batch` queued deploys of the app at the head's priority, by deployment id. The newest commit runs; the rest become `superseded` (with `superseded_by_id`, `finished_at`, an event, and their queue entries deleted) in the same transaction. `max_batch` is per app, default 10, range 1 to 100; 1 disables batching within a priority. Commit order is first-enqueue order (lowest deployment id for that SHA), so a redeploy of an older commit keeps its place.
2. **Urgent is a priority.** Priorities are `normal` (0), `urgent` (100) and `rollback` (200). A claimed urgent deploy also supersedes every queued lower-priority deploy of the app with a lower id whose commit was first seen before the urgent commit, not bounded by `max_batch` (so `max_batch: 1` does not disable it). Newer deploys and newer commits stay queued.
3. **One rule:** batch within the head's priority, then supersede older lower-priority deploys. Nothing supersedes a commit first seen after the winner's. Rollbacks never batch, are never superseded and never supersede anything in the queue. Outside the queue, the engine also supersedes a queued automatic deploy that changes nothing deployable since the last succeeded deployment, naming that deployment even when it is older or a rollback ([ADR 0024](0024-skip-commits-that-change-nothing-deployable.md)).
4. **No preemption.** An active deployment outranks queued entries of its app, even after its lease expires. Urgent means next, not now.
5. **Enqueue is idempotent per app and commit.** A request for a commit that already has a queued or in-flight deploy returns it; an urgent request raises a queued one to urgent.

## Options considered

### Batch at enqueue

Keeps the queue short, but the bound would be meaningless (with five queued and a limit of three, nothing decides that `c3` then `c5` run) without extra window state. Claim time is the only point where "the next deploy" is defined. Rejected.

### Urgent bounded by `max_batch`

One bound, but a hotfix `c5` that jumped `c1`…`c4` with a limit of one would be followed by a deploy of `c4`, reverting the hotfix. Urgent is an explicit override that already ships everything up to its commit. Rejected.

### Urgent preempts in-flight work

Saves a few minutes, but the cancelled deploy may already have pinned, leaving git and the cluster mid-change, and the one-active-deployment index rejects the new one until the old is terminal. Rejected; rollbacks take over by having the engine make the failing deployment terminal first ([ADR 0002](0002-rollback-is-a-new-deployment.md)).

### Ancestry-aware batching

Asking GitHub whether one commit contains another would be exact for out-of-order merges, but the queue has no GitHub access and the round trip would sit on the claim path. Enqueue order is close enough for merges to one branch. Rejected.

## Consequences

- A merge burst produces at most one deploy per `max_batch` commits, and the newest commit always deploys eventually.
- Superseded deploys are terminal and visible in history with the deployment that replaced them.
- An urgent deploy ships everything older than it; to skip work in between, cancel it.
- An urgent redeploy of an older commit runs first and leaves newer queued commits to run after it, so the newest commit is never dropped.
- Batching adds a window select and a supersede update to the claim transaction, on rows of one already-locked app.
- Accepted risk: a commit doorstep has never seen that is enqueued out of order (a late webhook for an older commit) is treated as newer. Intake enqueues in merge order, so this needs out-of-order webhook delivery.
