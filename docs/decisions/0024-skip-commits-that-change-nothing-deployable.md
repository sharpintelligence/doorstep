# 0024: Skip commits that change nothing deployable

- Status: Proposed
- Date: 2026-11-30

## Context

Intake queues every green commit on a followed branch. A merge that only touches documentation therefore runs a full deploy: pin, Argo CD sync, rolling update and soak, for an image that behaves exactly like the running one. CI rebuilds the image for every commit and stamps the commit into it, so the digest differs even when nothing deployable changed, and doorstep cannot tell from the image that the deploy is pointless. These deploys should be skipped for every app without per-app setup, including a docs-only merge that lands while a code deploy is queued or running. A skipped commit must still be visible where operators look for deploys, the history, and say in plain language why it did not deploy.

## Decision

1. Intake skips a green commit when every file it changes since the target's current deployment matches a set of ignore paths. The skip is recorded as a deployment of kind `deploy` that ends in the terminal state `skipped`: inside the settle transaction intake inserts the deploy it would have queued (target, source, requester, commit, image), records its `queued` event and moves it from `queued` to `skipped` with the reason as the event message. It never gets a queue entry. The tracked commit links the deployment and also gets `skipped_at` and `skip_reason`, which the previous release reads.
2. The baseline is the newest succeeded deployment of the target, of any kind, which is what the cluster runs. Without one, the commit deploys.
3. The change is read with GitHub's compare API from the baseline to the head. The commit is skipped only when the head is ahead of the baseline, the file list is complete (fewer than 300 files) and not empty, and every changed path, including the old path of a rename, matches. Behind, diverged, identical, a missing commit or any read error deploys as before; errors are logged at `warn`. A skip never blocks a deploy.
4. Inside the settle transaction the block check runs first, then the skip, then the enqueue. A blocked commit stays blocked and open.
5. The ignore paths are built in for every app: `**/*.md`, `**/*.markdown`, `docs/**`, `LICENSE`, `LICENSE.*`, `NOTICE`, `CODEOWNERS`, `.github/CODEOWNERS`, `.github/ISSUE_TEMPLATE/**`, `.github/PULL_REQUEST_TEMPLATE*`, `.gitignore`, `.gitattributes` and `.editorconfig`. They never include `.github/workflows/**` or `.dockerignore`, which can change the image. `source.ignore_paths` adds patterns per app and `source.default_ignore_paths: false` drops the built-in ones. Patterns use `path.Match` per segment plus a whole-segment `**`, and are validated when the configuration loads.
6. Migration detection is unchanged: it ranges from the last deploy that was not skipped, so the commits a skip passes over are inspected with the next deploy that ships them.
7. The engine checks again when it claims a queued deploy that intake queued (source `webhook` or `poll`) at normal priority, before the before gates run. It applies the same comparison, with the same fail-open rules, against the baseline as it is at that moment. If every change matches, the deployment moves from `queued` to `skipped` under the claim's lease. Nothing is resolved or pinned and `deploy.started` is not sent. Manual, urgent and rollback deployments are never checked.
8. Both paths use one reason, built in `internal/deployable`: `No code changes since #<baseline>, which is already running.`, then the changed files when there are three or fewer, otherwise `<n> files changed, all docs or repository files (Markdown, docs/, licence, .gitignore).` when every file matches the built-in patterns and they are active, or `<n> files changed, all matching the app's ignore_paths.` Reasons are at most 200 characters; long names are shortened to their base names before the summary is used.
9. A skip sends `deploy.skipped`, which is off by default for Slack and webhooks. The GitHub deployment mirror ends an existing GitHub deployment as `inactive` with `Skipped: no code changes` and never creates one for it, so a commit skipped at intake leaves no GitHub deployment and one skipped at claim time ends the deployment its queueing created. No gate commit status is posted. `doorstep_intake_commits_skipped_total` counts both paths, and the deployment duration histogram records the outcome `skipped`.

## Options considered

- **Per-app path configuration only.** Rejected: every app would need the same list, so the behaviour is built in. The per-app keys remain as an extension.
- **Compare image digests and skip identical images.** Rejected: build arguments carry the commit, so digests always differ.
- **A commit trailer that asks for a skip.** Rejected: manual and easy to forget, and it trusts the author to judge what the image contains.
- **Use the newest queued or running deployment as the baseline too.** Rejected: a skip is permanent, so if that deployment then failed or was cancelled, the skipped commit's content would wait for the next code change with nothing to say so.
- **Decide only at intake.** Rejected: a docs merge that lands while a code deploy is queued or running is compared against the deployment before it, so the diff includes the in-flight code and the merge runs a redundant deploy after it succeeds.
- **Mark only the tracked commit at intake and end a claim-time skip as `superseded`.** Rejected: the two skips looked different in the history (an unnumbered row without a kind, and "superseded by" an older deployment, which reads backwards), and `superseded` would mean two things.
- **A terminal state `skipped`, with a deployment for every skip (chosen).** It needs a migration and a release of schema compatibility ([ADR 0023](0023-one-release-schema-compatibility.md)), and every reader of states learns it. In exchange both paths look the same everywhere deployments are listed, and `superseded` keeps meaning queue replacement only ([ADR 0003](0003-queue-batching-and-urgent.md)).

## Consequences

- Documentation-only merges no longer pin, sync or soak, and their changes ship with the next deploy. Each one costs a deployment row and number.
- A path that does change the image but matches a pattern, such as a Markdown file copied into it, is never deployed on its own. Such apps drop or narrow the defaults with `source.default_ignore_paths: false`.
- A skipped deployment is never a deploy baseline, a rollback target or the current deployment, since those read succeeded (or active and pinned) deployments only, and it offers no rollback in the UI.
- A deploy whose before gates are pending is checked again on every claim; a memo of compare results keeps that to one GitHub call per baseline and head.
- A manual deploy of a commit intake already queued returns the existing deployment, which keeps its `webhook` or `poll` source and can still be skipped at claim time; an urgent request raises its priority and so prevents that. A manual deploy of a commit that was skipped creates a new deployment.
- An empty commit still deploys, so `git commit --allow-empty` keeps working as a manual redeploy.
- Migration `00014` only widens the state `CHECK`s. A previous release reads a `skipped` row without error: it lists and filters it, never claims it (it has no queue entry and the claim query names its states), and never uses it as a baseline, rollback target or current deployment. It does treat the state as unfinished where it tests "not terminal": its deployment page offers a cancel button, which fails with an invalid-transition error, and keeps refreshing; and an external gate report for a skipped commit's SHA is stored on the skipped deployment instead of answering not found. Its migration detection can range from a skipped commit, which matters only if that docs-only commit carries a migration marker. A previous release still marks intake skips on the tracked commit only.
