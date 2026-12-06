# 0005: Pin commits, byte-preserving edits and trailers

- Status: Accepted
- Date: 2026-12-05

## Context

[ADR 0001](0001-go-and-core-design.md) makes git the record of what is deployed: doorstep writes digests into the GitOps repository (direct commit or a pull request it merges), or promotion commits to a promoted app's `deploy/<app>` branch ([ADR 0025](0025-promoted-apps-deploy-through-forward-only-branches.md)), and its trailers record what each pin or promotion replaced and what is blocked. Four things end up in other people's repositories and are expensive to change:

- how the file is written through the GitHub API;
- how a hand-maintained YAML file is edited;
- the commit message format doorstep parses back;
- how a pull request is merged without a human and without turning the App's write access into a way around review.

## Decision

### The Contents API writes the pin; the Git Data API writes deploy branches

A pin is one file, read with `GET /repos/{owner}/{repo}/contents/{path}?ref={branch}` and written with one `PUT` carrying the blob `sha` and `branch`: one commit per pin with a compare-and-set on the blob. Commits to other files never conflict; a concurrent edit of the same file returns `409`, and doorstep re-reads, re-edits and retries a bounded number of times. Branch protection and ruleset refusals (`409` or `422`) are recognised by message and not retried. No author is given, so GitHub attributes and signs the commit as the App.

A promoted app's commits on `deploy/<app>` (promotions, rollbacks and the `track` commits written while onboarding) are written with the Git Data API instead: create the tree (the promoted `main` tree with `.github/workflows` carried forward from the head), create a commit whose only parent is the branch head, then update the ref with `force: false`, which refuses the update if the branch moved. The branch has no other writer in normal operation, so the head compare-and-set does not contend with merges. [ADR 0025](0025-promoted-apps-deploy-through-forward-only-branches.md) records the tree, retry and foreign-head rules.

### Edits splice bytes; the parser only locates

The yaml v3 `Node` API finds the target scalar and its position. doorstep replaces exactly that scalar's characters in the original bytes (or inserts one `digest:` line in a kustomize `images` entry), keeping its quote style, then re-parses and requires the desired value at the same place and an unchanged node count. The document is never re-encoded. Shapes that cannot be spliced with certainty (block and multi-line scalars, anchors, aliases, merge keys, explicit tags, nulls, a flow mapping that needs an insert) are refused with `ErrUnsupportedYAML`. The pin location must already exist; doorstep never appends an `images` entry or creates a YAML path.

### The trailer vocabulary is fixed

The subject is `deploy(<app>): pin <image>@sha256:<12 hex>` or `rollback(<app>): ...`; on a deploy branch it is `promote(<app>): <owner/repo>@<12 hex>`, `rollback(<app>): <owner/repo>@<12 hex>` or `track(<app>): <owner/repo>@<12 hex>`, naming the `main` commit whose tree the commit carries. The last paragraph holds trailers in fixed order: `Doorstep-App`, `Doorstep-Deployment`, `Doorstep-Kind`, `Doorstep-App-Commit` (`owner/repo@<sha>`), `Doorstep-Image`, `Doorstep-Digest`, `Doorstep-Previous-Digest`, `Doorstep-Rollback-Of`, `Doorstep-Block` (repeated), `Doorstep-Unblock` (repeated), `Doorstep-URL`. Promotion commits leave out `Doorstep-Image`, `Doorstep-Digest` and `Doorstep-Previous-Digest`, and their `Doorstep-Block` and `Doorstep-Unblock` values name a blocked `main` commit as `owner/repo@<sha>` instead of a digest ([ADR 0026](0026-promoted-app-versions-and-blocks.md)); `track` commits carry only `Doorstep-App` and `Doorstep-App-Commit`. Values with control characters are rejected. `gitops.FormatMessage` and `gitops.ParseMessage` are the only writer and reader of pin and promotion messages.

Commits on an image app's staging branch ([ADR 0027](0027-ephemeral-staging-before-the-prod-pin.md)) are neither pins nor promotions. Their subject is `stage(<app>): <image>@sha256:<12 hex>` or `unstage(<app>): ...`, with the trailers `Doorstep-App`, `Doorstep-Deployment`, `Doorstep-Image` and `Doorstep-Digest`, and they are never read as deploy history or as a block record. They add or delete one file, `staging/<app>/<environment>.json`, through the Contents API, on an orphan branch doorstep creates once through the Git Data API; the file's fields (app, deployment, environment name and nonce, namespace, image repository, digest and full reference, overlay path and GitOps commit) are a contract with the user's ApplicationSet template, recorded in ADR 0027, decision 2.

### Pull requests are squash-merged by doorstep, and only when they hold nothing but its edit

The head branch is `doorstep/<app>-<deployment id>`, so a flow is rediscovered from GitHub after a restart without storing a pull request number. doorstep merges with `merge_method=squash`, its own title and message, and the head `sha` it validated; `405` and `409` mean "not yet", because GitHub enforces branch protection and doorstep does not reimplement it. Before each attempt the pull request must come from the GitOps repository itself and change exactly one file, equal to doorstep's edit of the current base; otherwise doorstep rewrites the file (when only content differs) or refuses with `ErrPullRequestTampered`.

## Options considered

### Contents API (chosen for pins) or Git Data API

The Git Data API takes five calls per pin (ref, blob, tree, commit, ref update) and its branch-head compare-and-set makes every unrelated commit on a busy GitOps branch a conflict. The Contents API does it in one call with a finer blob CAS. A deploy branch is the opposite case: a promotion replaces the whole tree with the `main` tree with `.github/workflows` carried forward, which the Contents API cannot write, and nothing else commits to the branch, so the head compare-and-set is exactly the check needed (Git Data API chosen for deploy branches).

### Byte splicing (chosen) or re-encoding the node tree

Re-encoding keeps comments but drops blank lines, re-indents sequences, normalises quoting and rewraps lines: a noisy diff on every deploy that can fight a repository's formatter. Splicing leaves every other byte identical, including CRLF and trailing comments, and the re-parse catches a wrong splice. Cost: fewer supported YAML shapes, which fail loudly.

### Appending a missing kustomize entry or YAML path

Would make a first deploy work without preparing the repository, but kustomize silently ignores an `images` entry that matches no container, so a typo would look like a successful deploy that changes nothing. Requiring the location surfaces mistakes as `ErrPinNotFound`.

### Squash (chosen), merge commit or rebase

The commit landing on the GitOps branch must carry doorstep's trailers, because that log is the audit record of previous digests and blocks. Squash gives exactly one commit with doorstep's message, whose SHA Argo CD syncs. A merge commit adds a second parent and the branch commit; rebase does not let doorstep set the message at merge time.

### Merging any open doorstep pull request

Trusting the branch name would let anyone with push access add commits to a doorstep branch and have the App merge them, bypassing review where the App is exempt. The checks reuse data doorstep already fetches and pin the merge to the checked head commit.

## Consequences

- Trailer names, the `doorstep/<app>-<id>` branch name and the `deploy/<app>` branch name are now part of users' repositories; renaming them needs a path that still parses old history.
- Pin files must be regular files of at most 1 MiB with the pinned value as a single-line string. Unusual YAML around the pin is an error.
- Pull request mode needs *Allow squash merging*, and the App on a bypass list where approving reviews are required.
- Postgres stores nothing about a pin beyond the commit SHA and previous digest; a crashed pin resumes from what GitHub shows.
- A rollback whose target digest is already pinned writes no commit, and an unblock is not a pin. [ADR 0009](0009-blocks-in-postgres-mirrored-to-git.md) carries those trailers on the app's next pin commit instead of writing empty commits.
