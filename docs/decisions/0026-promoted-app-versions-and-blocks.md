# 0026: A promoted app's version is the content of its paths

- Status: Accepted
- Date: 2026-12-06

## Context

Blocks and rollback targets need a notion of "the same version". For an image app the version is the digest, and the commit that built it is a second key that lets intake refuse a known-bad commit before resolving it ([ADR 0009](0009-blocks-in-postgres-mirrored-to-git.md)). Automatic rollback compares digests to decide whether the target is the failing version ([ADR 0020](0020-automatic-rollback.md)).

A promoted app ([ADR 0025](0025-promoted-apps-deploy-through-forward-only-branches.md)) has neither a digest nor a commit of its own. It runs the content of its `promote.paths` at a `main` commit of the GitOps repository, and `main` keeps moving after a rollback:

- Rolling back a promoted app restores `deploy/<app>` to an earlier tree, but the bad change is still on `main`. The next merge to the app's paths, even one unrelated to the failure, carries it again.
- A block on the bad `main` commit's SHA therefore stops nothing: every later commit has a different SHA.
- A block on the whole content of the paths stops only that exact content, which the next unrelated merge changes too.

The question is what a block holds back, and what identifies a rollback target, so that a rolled-back change is not promoted again automatically while new attempts to fix it are not held back. A held merge also says nothing on its own: whoever merges a values change beside a rolled-back chart bump learns only afterwards, from the app's page, that it will not deploy.

## Decision

### Version identity

A promoted app's version is the content of its paths at a `main` commit: every file under the paths in `promote.paths` and the build paths of `promote.images`, by path and blob SHA, leaving out files that match the app's ignore paths ([ADR 0024](0024-skip-commits-that-change-nothing-deployable.md)). A pin file of `promote.images` counts by its content with the pinned value replaced by a fixed placeholder, so a version does not change with a digest alone: the image is identified by its build inputs, and the pin doorstep writes to `main` after a promotion or rollback ([ADR 0025](0025-promoted-apps-deploy-through-forward-only-branches.md)) neither makes a new version nor lifts a block. Two deployments run the same version when those files are identical, whatever their `main` commits, so a documentation-only difference does not make a new version. This is the comparison used for:

- the rollback target: the newest succeeded promotion of the app with content different from the current deployment's, whose `main` commit is not blocked; every succeeded deployment of a promoted app has a promoted `main` commit, whether it wrote a promotion commit or, as a rollback to the content already carried, wrote none. A manual rollback skips deployments with the current version to reach the previous distinct version;
- automatic rollback's `same_version` outcome, when the target's version equals the failing deployment's ([ADR 0020](0020-automatic-rollback.md));
- candidacy and the claim-time skip, as [ADR 0025](0025-promoted-apps-deploy-through-forward-only-branches.md) describes.

### What a block holds

A block of a promoted app holds back a change, not a commit or a whole tree. It names a blocked `main` commit and records, for every file of the version that differs between the content doorstep keeps running and the blocked commit's content, the file's path and its blob SHA in the blocked content, with an absent marker for a file the blocked content deleted. Files matching the ignore paths are never part of the set.

- A rollback blocks the `main` commit of the deployment it reverts; the content kept running is the rollback target's.
- An operator blocks a `main` commit; the content kept running is what `deploy/<app>` carries when the block is created. Blocking a commit whose version equals the carried one is refused, since there is no change to hold.

A candidate is blocked while every one of those files still has its blocked content. Changing any of them, by a revert on `main`, a newer version or an edit, makes a new version that promotes and is gated as usual. A merge that leaves all of them untouched, such as an unrelated values change beside a rolled-back chart bump, is held back.

The block is checked at intake, in the settle transaction where commit blocks are checked: a blocked candidate stays tracked and open and is not enqueued, so merges that carry a blocked change leave no failed deployments. The engine checks again in `resolving`, after reading the candidate's tree, and fails a blocked candidate there with a reason naming the block and the files, for a deploy that was queued before the block existed or was requested manually. Rollbacks are never refused ([ADR 0009](0009-blocks-in-postgres-mirrored-to-git.md)).

Blocks of promoted apps live in the `blocks` table beside digest and commit blocks, and are created, cleared and audited the same way: in the rollback's transaction, or by an operator. Their git mirror is a `Doorstep-Block: owner/repo@<sha>` trailer naming the blocked `main` commit, and `Doorstep-Unblock` with the same value when the block is cleared, both riding on the app's next promotion commit. The file set is recomputed from git when blocks are rebuilt after losing Postgres ([ADR 0025](0025-promoted-apps-deploy-through-forward-only-branches.md)): it is the difference, under the app's paths and without ignored files, between the content kept running and the blocked commit's tree, where the content kept running is the tree of the commit that carries the `Doorstep-Block` trailer when that commit is the rollback that created the block, and the tree of its parent otherwise.

### Pull requests that carry a blocked change

Before the merge, doorstep marks open pull requests into the app's `main` with a `doorstep/<app>/blocked` commit status on their head, in doorstep's reserved status prefix ([ADR 0014](0014-external-gates-and-commit-status-mirror.md)). A pull request is marked for an app when it changes a counted file under the app's paths, by the compare of the current head of `main` with the pull request's head, which GitHub takes from their merge base; the base SHA a pull request reports is not used, since it can lag behind `main`. What is judged is what `main` would hold after the merge: the content of the current head of `main`, with each counted file the pull request changes set to its blob at the pull request's head, or removed when the head lacks it. A pull request branched before a blocked merge therefore carries that change once merged, and one branched after it no longer does once a fix reaches `main`. Conflicts are not modelled, and a truncated compare falls back to the head's whole content. The status is `failure` when an active block of the app holds that content, naming the block and its blocked commit, and `success` otherwise. Pull requests that change none of the app's files are not marked, since `main` holds whatever they leave alone.

doorstep lists open pull requests on the promoted apps' onboarding cadence, which is the intake poll interval, or a minute with polling off: at most the 100 most recently updated per repository and branch, with no webhook. Each round it reads the content of `main` again only when its head moved, re-checks blocks from Postgres, and posts only when a status changes. It reads each new pull request head once, at most 10 new heads per app per round: one compare, kept out of intake's compare cache, and the head's blobs of the changed files, from the commit and tree caches. The reads and the last posted status are kept in memory per app and head, and forgotten for heads no longer open whenever the app's list loads, so they stay within the listed pull requests. A head whose read fails, such as a fork whose commits cannot be read, is retried after 15 minutes rather than every round. Like the gate status mirror it is best effort and never affects deploys: a failed status is retried the next round, failures are logged at most hourly unless they change, and `source.statuses: false` turns it off.

Pros:

- Matches the commit block image apps already have, and costs nothing to check.

Cons:

- Stops nothing in practice: the next merge has another SHA and still contains the change.

### Block the whole content of the paths

Pros:

- One key per block, compared exactly; refuses a re-run of the identical version.

Cons:

- The next merge to the paths changes the content, so an unrelated values change re-promotes the rolled-back chart bump with nothing to stop it.

### Block the changed files' contents, held while all of them are unchanged (chosen)

Pros:

- Follows the change itself: as long as `main` still has the reverted files exactly, the version is held back, whatever else merges beside it.
- A fix (a newer chart, a revert, an edited value) unblocks by itself, so a block never needs an operator just because a fix merged.
- Git-native: paths and blob SHAs, comparable from the compare intake already makes per candidate.

Cons:

- A merge that changes any one of the files, even trivially (a `Chart.lock` digest refresh), unblocks the rest of the change, which then relies on gates and automatic rollback again.
- A block holds back every later merge to the paths until one of the files changes, so an urgent unrelated change to the same app needs the block cleared or the change reverted on `main`.

### Block the changed files' contents, held while any of them is unchanged

Pros:

- Stricter: only a candidate that changed every reverted file promotes on its own.

Cons:

- A fix that corrects one file of a two-file change (the value, not the chart version) stays blocked until an operator clears it, which turns a block from "do not retry this" into a manual gate on fixes.

### Hold the app until an operator clears it

Pros:

- The simplest rule and the safest: nothing promotes after a rollback without a person.

Cons:

- Every rollback, including an automatic one at night, stops all promotions of the app until someone acts, even after a fix merged; blocks of image apps never do that.

### Mark pull requests from `pull_request` webhooks

Pros:

- The status appears seconds after a push to the pull request.

Cons:

- Needs a new event subscription on every installed App, and a missed delivery leaves a pull request unmarked until its next push.
- Blocks are created and cleared without any pull request event, so open pull requests would need a second, polled pass anyway to follow them.

### Poll open pull requests (chosen)

Pros:

- One pass follows both new heads and blocks created or cleared, with the permissions and events the App already has, and with webhooks inactive.
- Bounded: one list call per repository each round, GitHub reads only for new heads (at most 10 per app per round) and for a moved `main`, one Postgres query per app.

Cons:

- A status lags a push, a merge to `main` or a block by up to a poll interval (longer for a burst of new heads), and more than 100 open pull requests into one branch leaves the oldest unmarked.
- Every replica marks pull requests on its own; the statuses are identical, so the cost is duplicate API calls.

### No signal before the merge

Pros:

- Nothing to build; the app's page already shows the block holding a merge.

Cons:

- The person merging learns that the merge will not deploy only after it, and only by looking at doorstep.

## Consequences

- Open pull requests that touch a promoted app's paths carry a `doorstep/<app>/blocked` status: `failure` while a block would hold their content, `success` once they change a blocked file or the block is cleared. It cannot be a required check, because pull requests that touch none of the app's files never get it.

- After a rollback, `main` and the cluster diverge on purpose: the app runs the target content while `main` still holds the change. Promotions of the app resume when `main` changes one of the blocked files or an operator clears the block.
- A merge that carries a blocked change stays an open tracked commit at intake, as a blocked commit of an image app does, and the app's page shows the block that holds it. Only a deploy queued before the block or requested manually fails in `resolving`.
- A promotion can carry several merges (batching, or a change to a shared path such as `kubernetes/app-baseline` beside the app's own), and a rollback cannot tell which file caused the failure, so all of them join the block's file set. Under the hold-while-all rule a later change to any of them, including another app's change to a shared path, unblocks the rest; the next attempt is gated and, with `auto_rollback`, rolled back again.
- Ignored files never make a version distinct, never join a block and never unblock one.
- Promoted app blocks reach git as `Doorstep-Block` and `Doorstep-Unblock` trailers whose values name a `main` commit (`owner/repo@<sha>`), a second value form beside digests, and only with the app's next promotion commit.
- Content identity makes a rollback whose target content equals the current content a no-op that writes no commit, and an automatic rollback to identical content ends `same_version` without blocking.
