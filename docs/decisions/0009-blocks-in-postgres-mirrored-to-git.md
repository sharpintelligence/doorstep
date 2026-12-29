# 0009: Blocks live in Postgres and are mirrored to git

- Status: Accepted
- Date: 2026-12-28

## Context

A rollback must stop the version it replaces from being deployed again automatically ([ADR 0001](0001-go-and-core-design.md), decision 5). ADR 0001 has the rollback's pin commit carry `Doorstep-Block` and an unblock carry `Doorstep-Unblock`, with the vocabulary fixed by [ADR 0005](0005-pin-commits-and-trailers.md). Two cases have no commit to carry them:

- A rollback whose target digest is already pinned writes no commit.
- An unblock is not a pin.

A block also needs a key. ADR 0001 blocks digests, but intake knows only the commit SHA when it enqueues (the tag is the SHA; the digest is resolved later), so a digest-only block cannot stop an automatic deploy at intake. And a rollback request must not queue the rollback and then lose its block.

## Decision

- **Postgres is the operational source of truth.** A `blocks` row records a block per app with a digest, a commit SHA (with its source repository), or both. A rollback blocks the replaced deployment's digest and, unless the target was built from the same commit, its commit. When the target has the same digest, which only an app with `gitops.pin_source_ref` rolls back to ([ADR 0005](0005-pin-commits-and-trailers.md)), only the commit is blocked. Lookups match either key. For an app with several images the digest is that of the set ([ADR 0030](0030-image-apps-deploy-several-images-as-one-version.md)), and a block that names one image's digest holds every set with that image. A promoted app's block is a content block instead: it names a blocked `main` commit and the files of the change it holds, by path and blob SHA, and holds a candidate while all of them are unchanged ([ADR 0026](0026-promoted-app-versions-and-blocks.md)). The row is written in the same transaction as the rollback request (cancel, enqueue, block, audit), or as a manual block or unblock with its audit row, and takes effect at once.
- **Intake refuses blocked commits** where it enqueues, inside the settle transaction, under the app row lock that rollback requests also take. **The engine refuses blocked digests** right after resolving a deploy. Content blocks are checked at the same two points: intake leaves a blocked candidate open in the settle transaction, and the engine refuses it in `resolving` after reading its tree. The queue and store do not refuse enqueues, and rollbacks are never refused.
- **Git is an eventually consistent mirror.** A digest block or a promoted app's content block not yet in git, and such a block cleared after its block reached git but before its unblock did, are the app's *pending trailers*. The engine adds them to the app's next pin commit, or a promoted app's next promotion commit, as `Doorstep-Block` and `Doorstep-Unblock` and then records that commit's SHA on the rows. A rollback that writes a pin or promotion commit therefore carries its own block, as ADR 0001 describes, except an image app's commit-only block: a rollback between two commits with one digest writes a pin commit with no `Doorstep-Block`, and its block exists only in Postgres. doorstep does not read blocks back from git, except that a promoted app's blocks are rebuilt from its `deploy/<app>` log once per app, recorded by an explicit restore marker in Postgres, not inferred from whether the app has deployments ([ADR 0025](0025-promoted-apps-deploy-through-forward-only-branches.md)).
- **A block that no longer holds anything back is retired, not cleared.** A block is retired once an automatic deploy of its app (one intake queued from a webhook or poll, not a manual deploy or a rollback) that was created after the block, and after the block last refused a commit or a deploy, has succeeded: the branch has moved past the blocked version. Each refusal stamps the block row (`last_held_at`): intake in the settle transaction where it refuses the commit, and the engine when it fails a deploy in `resolving`, so a block that refuses something again is no longer retired. When several blocks match one commit, intake stamps the one it reports. Retirement is derived when blocks are read and changes no enforcement: a retired block still refuses a manual deploy of its version and is still skipped as a rollback target. It only moves the block into a collapsed group on pages and out of the count of blocks holding something back. Clearing stays an operator's decision that the block was a mistake, recorded in git as `Doorstep-Unblock`.
- **No empty commits and no write path of their own.** A block or unblock with no pin or promotion commit to ride on waits for the next one. The Git Data API writes promotion commits ([ADR 0025](0025-promoted-apps-deploy-through-forward-only-branches.md)), never a commit made only to carry a trailer.

## Options considered

### Postgres first, trailers on the next pin commit (chosen)

No new GitHub write path: trailers reuse the pin commit written anyway, so commit mode, pull request mode and branch protection all work the same. Postgres answers "is this blocked?" with one indexed query inside the transactions that need it, so rollback requests and intake cannot disagree. Cost: a block or unblock reaches git only with the app's next pin. For unblocks the lag is fail-safe (git still says blocked). A block whose rollback wrote no commit is in Postgres only until the next pin, or forever if the app is never pinned again, so a restore purely from git could miss it.

### An empty commit per block or unblock

Keeps git complete at once, but needs the Git Data API (blob, tree, commit, ref update) as a second write path with its own retry and conflict rules. A direct ref update is refused under branch protection, pull request mode would need an empty pull request per unblock, and the GitOps branch fills with commits that change nothing.

### Git as the source of truth

Reading blocks from the GitOps log on every intake decision and resolve costs GitHub calls on the hot path, cannot be atomic with a rollback request, and still needs somewhere to keep a block until a commit carries it.

### Blocking digests only

Intake would enqueue a blocked commit anyway, and the deploy would fail after resolving, producing a failed deployment and notification for every push of a known-bad commit. Keying on the commit too lets intake stop it quietly; the digest key still catches the same image rebuilt under another commit.

### Clearing blocks automatically once the branch moves past them

Keeps the list short with no new state, but deletes the protection a block still gives against a manual deploy of the blocked version or its choice as a rollback target, and writes a `Doorstep-Unblock` that says the version was found fine when nobody judged it. Retiring keeps the protection and the record, and still keeps stale blocks out of the way.

## Consequences

- The `blocks` table (migration 00008) is the record of what is blocked. `LastSuccessfulDeployment` skips blocked digests and, for an app with `gitops.pin_source_ref`, deployments of blocked commits. A promoted app's rollback target is chosen separately: the newest succeeded promotion with content different from the current deployment's whose `main` commit is not blocked. So neither automatic nor operator rollbacks pick a blocked target; a rollback to a named deployment or digest is refused the same way. Image apps without the option are unaffected by commit blocks when a target is chosen, since their versions are digests.
- The engine calls `BlockList.Blocked` after resolving a deploy, `PendingTrailers` before every pin and `MarkMirrored` after a pin that wrote a commit.
- Commit-only blocks of image apps live in Postgres only: their trailers carry digests. The `owner/repo@<sha>` value form is used only for promoted apps' content blocks, which have no digest. Restoring from git alone loses an image app's commit-only blocks, including the block a same-digest rollback writes, so the replaced commit could be deployed again.
- A block that holds nothing back is retired once a later automatic deploy succeeds (migration 00031 adds `last_held_at`). Retirement is computed on read for listings and the navigation count; the checks in intake, the engine and rollback target selection ignore it.
