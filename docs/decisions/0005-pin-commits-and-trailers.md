# 0005: Pin commits, byte-preserving edits and trailers

- Status: Accepted
- Date: 2026-12-28

## Context

[ADR 0001](0001-go-and-core-design.md) makes git the record of what is deployed: doorstep writes digests into the GitOps repository (direct commit or a pull request it merges), or promotion commits to a promoted app's `deploy/<app>` branch ([ADR 0025](0025-promoted-apps-deploy-through-forward-only-branches.md)), and its trailers record what each pin or promotion replaced and what is blocked. Some overlays also take their manifests from the app's own repository through a kustomize remote URL with `?ref=`, so what is deployed is the digest and that ref together. Five things end up in other people's repositories or clusters and are expensive to change:

- how the file is written through the GitHub API;
- how a hand-maintained YAML file is edited;
- the commit message format doorstep parses back;
- how a pull request is merged without a human and without turning the App's write access into a way around review;
- which deployment identifier those commits, branch names and other machine-read names carry.

People read deployments by number in the UI, the CLI and notifications. A number that counts across all apps (an app's first deployment shown as #58) means nothing to them, while the identifiers doorstep parses back out of git and the cluster must stay stable across upgrades.

## Decision

### The Contents API writes the pin; the Git Data API writes deploy branches

A pin is one file, read with `GET /repos/{owner}/{repo}/contents/{path}?ref={branch}` and written with one `PUT` carrying the blob `sha` and `branch`: one commit per pin with a compare-and-set on the blob. Commits to other files never conflict; a concurrent edit of the same file returns `409`, and doorstep re-reads, re-edits and retries a bounded number of times. Branch protection and ruleset refusals (`409` or `422`) are recognised by message and not retried. No author is given, so GitHub attributes and signs the commit as the App.

A promoted app's commits on `deploy/<app>` (promotions, rollbacks and the `track` commits written while onboarding) are written with the Git Data API instead: create the tree (the promoted `main` tree with `.github/workflows` carried forward from the head), create a commit whose only parent is the branch head, then update the ref with `force: false`, which refuses the update if the branch moved. The branch has no other writer in normal operation, so the head compare-and-set does not contend with merges. [ADR 0025](0025-promoted-apps-deploy-through-forward-only-branches.md) records the tree, retry and foreign-head rules.

### Edits splice bytes; the parser only locates

The yaml v3 `Node` API finds the target scalar and its position. doorstep replaces exactly that scalar's characters in the original bytes (or inserts one `digest:` line in a kustomize `images` entry), keeping its quote style, then re-parses and requires the desired value at the same place and an unchanged node count. The document is never re-encoded. Shapes that cannot be spliced with certainty (block and multi-line scalars, anchors, aliases, merge keys, explicit tags, nulls, a flow mapping that needs an insert) are refused with `ErrUnsupportedYAML`. The pin location must already exist; doorstep never appends an `images` entry or creates a YAML path.

### The source ref is pinned in the same commit, on request

With `gitops.pin_source_ref` (kustomize pins only), the same edit also sets the `ref` query value of every `resources` and `components` entry that is a remote URL of the app's `source.repo` on the configured GitHub host to the full commit SHA of the deployment. Each entry is spliced like the digest: only that scalar changes, its quote style and the other query parameters are kept, and the re-parse must find the new ref in every entry, the digest in place and the node count unchanged. At least one such entry must exist and each must already carry `ref`; doorstep never adds an entry or a parameter (`ErrPinNotFound`). A pin counts as already written only when both the digest and every ref match, and the pull request check compares the whole file, so a head branch with the right digest and another ref is rewritten. A rollback pins the commit of the deployment it returns to. The option applies to image apps only: a promoted app deploys from `source.repo` and has no pin, so `gitops.pin_source_ref` is refused with `promote.paths`.

For such an app, the deployed version is the digest and the commit together. Checking that a deploy is still pinned after its after gates also requires every source ref on the GitOps branch to be the deployment's commit, so reverting only a `?ref=` by hand fails the deployment like reverting the digest does. The ref is compared only when the deployment's own pin commit holds that ref, so a deploy pinned before the option was turned on, or one that wrote no pin commit because the pin was already in place, is judged by its digest. Rollback targeting and the automatic rollback's `same_version` outcome compare digest and commit, so a manifest-only merge whose build reproduces the same digest is a distinct version: a rollback can return to the deployment before it, and blocks only the replaced commit, since blocking the shared digest would block the target too. Rollback targets skip deployments of blocked commits as well as blocked digests.

### Several images are one edit

An app with several images ([ADR 0030](0030-image-apps-deploy-several-images-as-one-version.md)) pins all of them in one file, so a pin is still one `PUT`, one commit and a pull request with one file. The digests are spliced one after the other, each like a single one, and the result is checked for all of them. If one pin location is missing, nothing is written.

### A deployment has a global id for machines and a per-app number for people

`deployments.id` stays the key that every table, lock, event and parser uses. Each deployment also has a `number`, counted from 1 per app and environment in creation order and unique for the app (`deployments_app_id_number_key`). A `BEFORE INSERT` trigger assigns it from a counter on the app's row (`apps.deployment_seq`); every insert path locks the app's row first, in the global lock order apps, deployments, queue entries, gate results, so two inserts for one app never share or skip a number. Because the trigger, not the binary, assigns it, rows inserted by the previous release during a rolling update are numbered too. The expand migration that added it numbered existing deployments per app in id order.

What people read uses the number, written `#<number>`: the web UI, whose deployment pages live at `/apps/<app>/deployments/<number>`; the CLI's output and its `<app> <number>` arguments; notification text; GitHub deployment and commit status descriptions and their links; event, failure, block and migration reasons; and `rollback --to`. In a pin or promotion commit message the first sentence names it without `#` (`Deploy <image>@<digest> to blog as deployment 7, ...`, `..., reverting deployment 6.`), because GitHub links `#<n>` in a commit message to issue or pull request `n` of the GitOps repository.

What doorstep parses back keeps the id:

- `Doorstep-Deployment` and `Doorstep-Rollback-Of`, which match a branch head to its deployment ([ADR 0025](0025-promoted-apps-deploy-through-forward-only-branches.md)) and which every earlier commit carries as an id;
- the pull request head branch `doorstep/<app>-<deployment id>`, by which an open flow, including one opened before an upgrade, is found again;
- staging environment, Application and namespace names ([ADR 0027](0027-ephemeral-staging-before-the-prod-pin.md));
- event data, audit details, the GitHub deployment payload (`doorstep_deployment_id`, by which doorstep finds its own GitHub deployment again) and every API field named `id` or `*_id`. The API adds `number` and `*_number` beside them, and app-scoped routes by number.

`/deployments/<id>` in the UI and `/api/v1/deployments/{id}` keep working; the UI route redirects to the numbered page, so links in earlier notifications, commit statuses and `Doorstep-URL` trailers still open. `Doorstep-URL` now links the numbered page.

### The trailer vocabulary is fixed

The subject is `deploy(<app>): pin <image>@sha256:<12 hex>` or `rollback(<app>): ...`; on a deploy branch it is `promote(<app>): <owner/repo>@<12 hex>`, `rollback(<app>): <owner/repo>@<12 hex>` or `track(<app>): <owner/repo>@<12 hex>`, naming the `main` commit whose tree the commit carries. The last paragraph holds trailers in fixed order: `Doorstep-App`, `Doorstep-Deployment`, `Doorstep-Kind`, `Doorstep-App-Commit` (`owner/repo@<sha>`), `Doorstep-Image`, `Doorstep-Digest`, `Doorstep-Previous-Digest`, `Doorstep-Rollback-Of`, `Doorstep-Block` (repeated), `Doorstep-Unblock` (repeated), `Doorstep-URL`. For several images the subject is `deploy(<app>): pin <n> images of <owner/repo>@<12 hex>`, the text lists each `<image>@<digest>`, `Doorstep-Image` is repeated with `<image>@<digest>` as its value, and `Doorstep-Digest` and `Doorstep-Previous-Digest` hold the digests of the sets. A `Doorstep-Previous-Image` trailer per image, `<image>@<digest>`, records what it replaced, which a pin that resumes reads back. Promotion commits leave out `Doorstep-Image`, `Doorstep-Digest` and `Doorstep-Previous-Digest`, and their `Doorstep-Block` and `Doorstep-Unblock` values name a blocked `main` commit as `owner/repo@<sha>` instead of a digest ([ADR 0026](0026-promoted-app-versions-and-blocks.md)); `track` commits carry only `Doorstep-App` and `Doorstep-App-Commit`. Values with control characters are rejected. `gitops.FormatMessage` and `gitops.ParseMessage` are the only writer and reader of pin and promotion messages.

Commits on a staging branch ([ADR 0027](0027-ephemeral-staging-before-the-prod-pin.md)) are neither pins nor promotions. For an image app with one image their subject is `stage(<app>): <image>@sha256:<12 hex>` or `unstage(<app>): ...`, with the trailers `Doorstep-App`, `Doorstep-Deployment`, `Doorstep-Image` and `Doorstep-Digest`; for a promoted app or one with several images it is `stage(<app>): <owner/repo>@<12 hex>` or `unstage(<app>): ...`, naming the merged `main` commit, with `Doorstep-App`, `Doorstep-Deployment` and `Doorstep-App-Commit` instead of the image trailers. They are never read as deploy history or as a block record. They add or delete one file, `staging/<app>/<environment>.json`, through the Contents API, on an orphan branch doorstep creates once through the Git Data API; the file's fields (app, deployment, environment name and nonce, namespace, image repository, digest and full reference, overlay path and GitOps commit, and the source repository, deployed commit and whether the app pins the source ref; for a promoted app no image fields, and the app's promote paths) are a contract with the user's ApplicationSet template, recorded in ADR 0027, decision 2.

### Pull requests are squash-merged by doorstep, and only when they hold nothing but its edit

The head branch is `doorstep/<app>-<deployment id>`, so a flow is rediscovered from GitHub after a restart. doorstep merges with `merge_method=squash`, its own title and message, and the head `sha` it validated; `405` and `409` mean "not yet", because GitHub enforces branch protection and doorstep does not reimplement it. Before each attempt the pull request must come from the GitOps repository itself, still merge into `gitops.branch`, and bring exactly one file to it, equal to doorstep's edit of the current base; otherwise doorstep rewrites the file (when only content differs) or refuses with `ErrPullRequestTampered`. It compares the head commit with `gitops.branch` itself, because the number of changed files GitHub reports can still belong to a base the pull request had a moment ago. The merge API cannot pin the base branch, so doorstep reads the pull request again right before the merge and reads back afterwards which branch received it. A pin that landed on another branch fails the deployment with `ErrPullRequestMisplaced`, naming the commit and the branch for a person to undo.

Before it asks for a merge, doorstep records the pull request's number on the deployment. Every later attempt, and a cancellation, first reads that pull request by its number, so a lost answer or a restart cannot hide where the pin went. While it cannot be read, the pin may be live: doorstep tries again until the pin timeout and then fails the deployment with a reason that says so (`ErrMergeUnverified`). It does not close the pull request or roll back, and the queue moves on. A later deploy finds either state and works from what `gitops.branch` holds. When a deployment was cancelled after the merge was asked for, a misplaced pin or an unknown outcome is reported once.

A pull request from the same head branch into another base can also belong to another installation that shares the GitOps repository, or to an earlier `gitops.branch`. One that doorstep cannot identify by number counts only when GitHub's own events show that its base was changed, which nobody with write access can fake or remove. It then fails the deployment with `ErrPullRequestRetargeted` and asks for a check, never for a revert.

## Options considered

### Numbering: a counter on the app row assigned by a trigger (chosen), the largest number plus one, a sequence per app, or numbering when read

Taking the largest number plus one under the same app lock gives the same numbers but reads the app's rows on every insert, and would reuse a number if a row were ever removed. A Postgres sequence per app needs DDL whenever an app appears and leaves gaps when a transaction rolls back. Numbering when read (`row_number()` over the app's history) needs a window over every row of the app in each query and cannot be looked up by number cheaply. Assigning the number in Go instead of a trigger would leave rows inserted by the previous release during a rolling update without one.

### Moving the machine identifiers to the number as well

Trailers, head branches and staging names would read better with the number, and an app-prefixed name would still be unique. But each is parsed back: commits already in history, pull requests already open and staging environments already running carry an id, and after the change the same digits would have two meanings, so a parser could match the wrong deployment. Keeping the id costs nothing a person sees, because each of these also carries the app and the commit message names the number.

### A `Doorstep-Deployment-Number` trailer

Not added: the first sentence of the message names the number for people and `Doorstep-URL` links the numbered page, so the trailer would have no reader, and the vocabulary stays fixed.

### `rollback --to`: the number (chosen), the id with a new `--to-number`, or an `id:` prefix

A rollback target is picked from the app page or `doorstep deployments`, which show numbers. Keeping `--to` for the id and adding `--to-number` would make a copied `#7` silently roll back to whichever deployment has id 7. An `id:` prefix is syntax nothing needs yet. So `--to` takes the number, written `7` or `#7`; a number the app does not have is refused with the app's range (`blog has no deployment #9; its deployments are #1 to #7`), and the output names the target as `#7 (id 58)`, as does the confirmation for a rollback across a release flagged as not safely reversible. The API keeps `to_deployment_id` beside `to_deployment_number`, so an older CLI keeps working.

### Naming a deployment in `doorstep deployment` and `doorstep cancel`

Both take `<app> <number>`. The id needs `--id`: a bare integer looks like the number the CLI prints, and `doorstep cancel 7` would otherwise cancel whatever deployment of any app has id 7.

### Contents API (chosen for pins) or Git Data API

The Git Data API takes five calls per pin (ref, blob, tree, commit, ref update) and its branch-head compare-and-set makes every unrelated commit on a busy GitOps branch a conflict. The Contents API does it in one call with a finer blob CAS. A deploy branch is the opposite case: a promotion replaces the whole tree with the `main` tree with `.github/workflows` carried forward, which the Contents API cannot write, and nothing else commits to the branch, so the head compare-and-set is exactly the check needed (Git Data API chosen for deploy branches).

### Byte splicing (chosen) or re-encoding the node tree

Re-encoding keeps comments but drops blank lines, re-indents sequences, normalises quoting and rewraps lines: a noisy diff on every deploy that can fight a repository's formatter. Splicing leaves every other byte identical, including CRLF and trailing comments, and the re-parse catches a wrong splice. Cost: fewer supported YAML shapes, which fail loudly.

### Appending a missing kustomize entry or YAML path

Would make a first deploy work without preparing the repository, but kustomize silently ignores an `images` entry that matches no container, so a typo would look like a successful deploy that changes nothing. Requiring the location surfaces mistakes as `ErrPinNotFound`.

### Pinning the source ref: in the same commit (chosen), a second pin target, or flagging the change

An overlay that references the app repository's manifests at a fixed `?ref=` needs that ref bumped by hand whenever those manifests change, and nothing else notices. A CI check or pull request label in the app repository only serves one repository and leaves the bump manual. A notification naming the deploy whose commit range touched the manifests is general but best effort ([ADR 0006](0006-notifications-are-best-effort.md)), needs a new event type and still leaves the bump manual. A configured list of paths that need manual follow-up is a new concept that only nags. Pinning `ref` removes the manual step: the ref and the digest live in one `kustomization.yaml`, so one Contents API write keeps one commit per pin, and reverting that commit or rolling back restores manifests and image together. Cost: more editor code and URL parsing, and manifest changes in the app repository deploy on every merge behind the same gates, which is why it is opt-in. Rewriting only entries of `source.repo` keeps the edit from moving references to other repositories.

### Verifying the source ref: digest only, always, or when the pin commit pinned it (chosen)

Checking only the digest lets a hand revert of the ref pass, so a deployment is recorded as succeeded while other manifests run. Always requiring the deployment's commit fails a deploy that was pinned before the option was turned on, or before the overlay had a `?ref=`, although nothing outside doorstep changed. Comparing the ref only when the deployment's own pin commit holds it catches a revert and judges older pins by what they wrote, at the cost of reading the pin commit's file when the refs differ. Missing or unparseable source entries never fail a deploy as a configuration error: on the branch they count as a changed ref, at the pin commit as a ref that was not pinned. GitHub errors are retried like the digest read.

### Squash (chosen), merge commit or rebase

The commit landing on the GitOps branch must carry doorstep's trailers, because that log is the audit record of previous digests and blocks. Squash gives exactly one commit with doorstep's message, whose SHA Argo CD syncs. A merge commit adds a second parent and the branch commit; rebase does not let doorstep set the message at merge time.

### Merging any open doorstep pull request

Trusting the branch name would let anyone with push access add commits to a doorstep branch and have the App merge them, bypassing review where the App is exempt. The checks reuse data doorstep already fetches and pin the merge to the checked head commit.

## Consequences

- Trailer names, the `doorstep/<app>-<id>` branch name and the `deploy/<app>` branch name are now part of users' repositories; renaming them needs a path that still parses old history.
- Every deployment has two identifiers. Scripts that read `id` from the API keep working; one that passed an id to `doorstep deployment` or `cancel` must pass `--id`, and one that passed an id to `doorstep rollback --to` must pass the number. A web rollback form or confirmation rendered before the upgrade posts `to_deployment_id`, which is still honoured, and an older `?rollback=<id>` link still preselects that deployment; newer links use `?rollback_to=<number>`.
- Pin files must be regular files of at most 1 MiB with the pinned value as a single-line string. Unusual YAML around the pin is an error.
- With `gitops.pin_source_ref`, kustomize remote URL forms are part of what doorstep parses. An entry written in a form doorstep does not recognise as `source.repo` stays unpinned; when none is recognised, the pin fails with `ErrPinNotFound`. Only one app per kustomization may pin the source ref, because two apps would move the same entries to different commits. A source entry under `bases`, `generators` or `transformers` is refused with `ErrUnsupportedYAML` rather than left behind.
- With `gitops.pin_source_ref`, confirming a deploy reads the kustomization a second time, and up to a third time at the pin commit when the ref on the branch differs. Source entries that are removed or no longer agree on one ref count as a reverted ref. A rollback between two commits with one digest blocks only the replaced commit, and commit-only blocks are not mirrored to git ([ADR 0009](0009-blocks-in-postgres-mirrored-to-git.md)).
- Pull request mode needs *Allow squash merging*, and the App on a bypass list where approving reviews are required.
- Postgres stores nothing about a pin beyond the commit SHA and previous digest; a crashed pin resumes from what GitHub shows.
- A rollback whose target digest is already pinned writes no commit, and an unblock is not a pin. [ADR 0009](0009-blocks-in-postgres-mirrored-to-git.md) carries those trailers on the app's next pin commit instead of writing empty commits.
