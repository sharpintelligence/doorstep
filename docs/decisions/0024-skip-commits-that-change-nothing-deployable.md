# 0024: Skip commits that change nothing deployable

- Status: Accepted
- Date: 2026-11-30

## Context

Intake queues every green commit on a followed branch. A merge that only touches documentation therefore runs a full deploy: pin, Argo CD sync, rolling update and soak, for an image that behaves exactly like the running one. CI rebuilds the image for every commit and stamps the commit into it, so the digest differs even when nothing deployable changed, and doorstep cannot tell from the image that the deploy is pointless. The owner wants these deploys skipped for every app without per-app setup.

## Decision

1. Intake skips a green commit when every file it changes since the target's current deployment matches a set of ignore paths. The commit is recorded as skipped (`skipped_at`, `skip_reason` on its tracked commit) instead of queued, and stays closed.
2. The baseline is the commit of the target's newest succeeded deployment of any kind, which is what the cluster runs. Without one, the commit deploys.
3. The change is read with GitHub's compare API from the baseline to the head. The commit is skipped only when the head is ahead of the baseline, the file list is complete (fewer than 300 files) and not empty, and every changed path, including the old path of a rename, matches. Behind, diverged, identical, a missing commit or any read error deploys as before; errors are logged at `warn`. A skip never blocks a deploy.
4. Inside the settle transaction the block check runs first, then the skip, then the enqueue. A blocked commit stays blocked and open.
5. The ignore paths are built in for every app: `**/*.md`, `**/*.markdown`, `docs/**`, `LICENSE`, `LICENSE.*`, `NOTICE`, `CODEOWNERS`, `.github/CODEOWNERS`, `.github/ISSUE_TEMPLATE/**`, `.github/PULL_REQUEST_TEMPLATE*`, `.gitignore`, `.gitattributes` and `.editorconfig`. They never include `.github/workflows/**` or `.dockerignore`, which can change the image. `source.ignore_paths` adds patterns per app and `source.default_ignore_paths: false` drops the built-in ones. Patterns use `path.Match` per segment plus a whole-segment `**`, and are validated when the configuration loads.
6. Migration detection is unchanged: it still ranges from the last enqueued deploy, so the commits a skip passes over are inspected with the next deploy that ships them. Manual deploys are not affected.

## Options considered

- **Per-app path configuration only.** Rejected: every app would need the same list, and the owner wants the behaviour built in. The per-app keys remain as an extension.
- **Compare image digests and skip identical images.** Rejected: build arguments carry the commit, so digests always differ.
- **A commit trailer that asks for a skip.** Rejected: manual and easy to forget, and it trusts the author to judge what the image contains.
- **Use the newest queued or running deployment as the baseline too.** Rejected: a skip is permanent, so if that deployment then failed or was cancelled, the skipped commit's content would wait for the next code change with nothing to say so.
- **Skip by file paths against the newest succeeded deployment (chosen).** The decision needs one GitHub call per green commit and fails open. A docs merge during an in-flight deploy queues one redundant deploy, which batching usually folds into the in-flight one's successor.

## Consequences

- Documentation-only merges no longer pin, sync or soak, and their changes ship with the next deploy.
- A path that does change the image but matches a pattern, such as a Markdown file copied into it, is never deployed on its own. Such apps drop or narrow the defaults with `source.default_ignore_paths: false`.
- A docs-only merge that lands while a code deploy is queued or running is not skipped, because its diff against the last succeeded deployment includes that code.
- An empty commit still deploys, so `git commit --allow-empty` keeps working as a manual redeploy.
- Skipped commits are visible in logs and `doorstep_intake_commits_skipped_total`, but not in the API or web UI, which do not show tracked commits. No GitHub commit status is posted for a skip, as none is for a blocked commit.
- Migration `00013` is expand-only; a previous release ignores the new columns and may still deploy a commit this release skipped.
