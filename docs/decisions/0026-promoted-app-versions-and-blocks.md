# 0026: A promoted app's version is the content of its paths

- Status: Proposed
- Date: 2026-12-04

## Context

Blocks and rollback targets need a notion of "the same version". For an image app the version is the digest, and the commit that built it is a second key that lets intake refuse a known-bad commit before resolving it ([ADR 0009](0009-blocks-in-postgres-mirrored-to-git.md)). Automatic rollback compares digests to decide whether the target is the failing version ([ADR 0020](0020-automatic-rollback.md)).

A promoted app ([ADR 0025](0025-promoted-apps-deploy-through-forward-only-branches.md)) has neither a digest nor a commit of its own. It runs the content of its `promote.paths` at a `main` commit of the GitOps repository, and `main` keeps moving after a rollback:

- Rolling back a promoted app restores `deploy/<app>` to an earlier tree, but the bad change is still on `main`. The next merge to the app's paths, even one unrelated to the failure, carries it again.
- A block on the bad `main` commit's SHA therefore stops nothing: every later commit has a different SHA.
- A block on the whole content of the paths stops only that exact content, which the next unrelated merge changes too.

The question is what a block holds back, and what identifies a rollback target, so that a rolled-back change is not promoted again automatically while new attempts to fix it are not held back.

## Decision

### Version identity

A promoted app's version is the content of its paths at a `main` commit: the git tree (or blob) at each path in `promote.paths`, in configuration order. Two deployments run the same version when those objects are identical, whatever their `main` commits. This is the comparison used for:

- the rollback target: `LastSuccessfulDeployment` is the newest succeeded deployment of the app that wrote or confirmed a promotion and is not blocked; a manual rollback skips deployments with the current content to reach the previous distinct content;
- automatic rollback's `same_version` outcome, when the target's content equals the failing deployment's ([ADR 0020](0020-automatic-rollback.md));
- the skip baseline, as [ADR 0025](0025-promoted-apps-deploy-through-forward-only-branches.md) describes.

### What a block holds

A rollback of a promoted app blocks the change it reverted, not a commit or a whole tree. The block records, for every file under the app's paths that differs between the rollback target's content and the reverted deployment's content, the file's path and its blob SHA in the reverted content, with an absent marker for a file the reverted content deleted. It also records the reverted `main` commit for display and for the git mirror.

A candidate is blocked while every one of those files still has its blocked content. Changing any of them, by a revert on `main`, a newer version or an edit, makes a new version that promotes and is gated as usual. A merge that leaves all of them untouched, such as an unrelated values change beside a rolled-back chart bump, is refused.

The block is checked where a promotion's content becomes known: in `resolving`, after reading the candidate `main` commit. A blocked candidate fails there with a reason naming the blocking rollback and the files, and rollbacks are never refused, as for image apps ([ADR 0009](0009-blocks-in-postgres-mirrored-to-git.md)). Intake does not check content blocks, since it knows only the commit.

Blocks of promoted apps live in the `blocks` table beside digest and commit blocks, and are created, cleared and audited the same way: in the rollback's transaction, or by an operator. Their git mirror is a `Doorstep-Block: owner/repo@<sha>` trailer naming the reverted `main` commit, and `Doorstep-Unblock` with the same value when the block is cleared, both riding on the app's next promotion commit. The file list is recomputed from git when needed: it is the difference between the blocking rollback commit's tree and the reverted commit's tree under the app's paths.

## Options considered

### Block the reverted `main` commit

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
- Git-native: paths and blob SHAs, comparable from one tree read per candidate.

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

## Consequences

- After a rollback, `main` and the cluster diverge on purpose: the app runs the target content while `main` still holds the change. Promotions of the app resume when `main` changes one of the blocked files or an operator clears the block.
- A blocked candidate is a failed deployment with a clear reason, not a silent drop, so each merge that tries to carry a blocked change is visible in the history.
- Because intake does not check content blocks, a blocked candidate is queued and fails in `resolving`, costing one deployment row per attempt.
- Promoted app blocks reach git as `Doorstep-Block` and `Doorstep-Unblock` trailers whose values name a `main` commit (`owner/repo@<sha>`), a second value form beside digests, and only with the app's next promotion commit.
- Content identity makes a rollback whose target content equals the current content a no-op that writes no commit, and an automatic rollback to identical content ends `same_version` without blocking.
