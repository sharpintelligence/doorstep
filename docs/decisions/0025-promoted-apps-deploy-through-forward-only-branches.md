# 0025: Promoted apps deploy through forward-only deploy branches

- Status: Proposed
- Date: 2026-12-04

## Context

doorstep deploys apps whose image it builds from a repository it follows: it resolves `image:<commit SHA>` and pins the digest in the GitOps repository ([ADR 0001](0001-go-and-core-design.md), [ADR 0005](0005-pin-commits-and-trailers.md)). Most of what runs in a small cluster is not built that way. Argo CD itself, kube-prometheus-stack, Traefik, cert-manager, CloudNativePG and apps such as ntfy are third-party software described entirely in the GitOps repository: a Helm chart version in `Chart.yaml` and `Chart.lock`, digests in chart values, or `image:tag@sha256:...` in raw manifests. Renovate proposes their updates as pull requests to the GitOps repository, and each update is reviewed and merged there. There is no other repository whose merges doorstep could follow and no image for it to pin.

Today those Applications track the GitOps repository's `main`, so a merge is live as soon as Argo CD syncs it, with no queue, freeze lock, gate, retry, rollback or block. Those updates need the same queue, gates and rollback as built apps, without giving up the principle that merge is the approval ([ADR 0001](0001-go-and-core-design.md)): merging an update to `main` approves it, and doorstep decides when it reaches the cluster.

Constraints:

- doorstep never writes to the cluster or triggers a sync ([ADR 0001](0001-go-and-core-design.md), decision 2). What a prod Application runs can only change through git.
- The GitOps repository may be a private repository on a GitHub plan without rulesets or branch protection. Nothing in it, `main` or any other ref, can be restricted to the doorstep App, so the design cannot depend on protection. Its administrators and the installed GitHub Apps are its only writers.
- Git history is the record that survives losing Postgres: pin commits carry what was deployed, what each rollback reverted and which versions are blocked ([ADR 0005](0005-pin-commits-and-trailers.md), [ADR 0009](0009-blocks-in-postgres-mirrored-to-git.md)). Apps without pin commits need the same record.
- An Application can read several sources. In a typical layout every app under `kubernetes/apps/` has `kubernetes/app-baseline` as a second source, and kube-prometheus-stack reads `kubernetes/monitoring/alerting` beside its chart. The Application manifests themselves live on `main` and are applied by an app-of-apps.
- The Argo CD watcher treats a deploy as reached when the Application's synced revision is the pin commit or a commit that contains it.

Apps built from a repository doorstep follows are outside this decision. They keep their own repository as the trigger and pin digests to the GitOps branch as today; a deploy branch exists only because promoted apps have no other repository doorstep manages.

## Decision

### Promoted apps

A promoted app is configured with `promote.paths`, one or more directories or files in the GitOps repository, and without `image`, `pin` or `deploy.mode`. Its `source.repo` and `source.branch` are the GitOps repository and the branch whose merges approve changes (`main`). `source.required_checks`, `source.ignore_paths`, `source.default_ignore_paths`, `source.statuses` and `source.deployments` keep their meaning, applied to that repository. A pin file of an image app may not lie inside any promoted app's paths; promoted apps may share paths with each other.

The prod Application of a promoted app tracks the branch `deploy/<app>` instead of `main`. The name is fixed. doorstep never merges pull requests and never edits files for these apps; it writes commits to `deploy/<app>`. Apps doorstep does not manage keep tracking `main`.

### Promotion commits on a forward-only branch

Each promotion is one commit on `deploy/<app>`:

- its tree is exactly the tree of the promoted `main` commit, the whole repository and not only the app's paths;
- its only parent is the previous head of `deploy/<app>`;
- its subject is `promote(<app>): <owner/repo>@<12 hex>` for a deploy and `rollback(<app>): <owner/repo>@<12 hex>` for a rollback, naming the `main` commit whose tree it carries;
- its last paragraph holds trailers in the order of [ADR 0005](0005-pin-commits-and-trailers.md): `Doorstep-App`, `Doorstep-Deployment`, `Doorstep-Kind`, `Doorstep-App-Commit` (`owner/repo@<sha>` of the promoted `main` commit), `Doorstep-Rollback-Of`, `Doorstep-Block` and `Doorstep-Unblock` (repeated, with values of the form `owner/repo@<sha>`, see [ADR 0026](0026-promoted-app-versions-and-blocks.md)), `Doorstep-URL`. `Doorstep-Image`, `Doorstep-Digest` and `Doorstep-Previous-Digest` are absent; the previous version is the parent commit's `Doorstep-App-Commit`.

doorstep writes it through the Git Data API: read the head of `deploy/<app>`, create the commit with the `main` commit's tree and that head as parent, then update the ref with `force: false`. The fast-forward-only update is the compare-and-set: if the branch moved since it was read, GitHub refuses the update and doorstep re-reads the head and builds on it, a bounded number of times. doorstep never force-pushes `deploy/<app>` and never deletes it. A crashed promotion resumes from what GitHub shows: if the head already carries this deployment's `Doorstep-Deployment` trailer the commit was written; otherwise it is written again, and a commit left unreferenced by the crash is harmless.

A rollback is another forward commit whose tree is the tree of the rollback target's promoted `main` commit. A rollback whose target tree equals the current head's tree writes no commit, as a pin rollback to an already pinned digest writes none ([ADR 0005](0005-pin-commits-and-trailers.md)). Pending `Doorstep-Block` and `Doorstep-Unblock` trailers ride on the app's next promotion commit, with no empty commits ([ADR 0009](0009-blocks-in-postgres-mirrored-to-git.md)).

`git log deploy/<app>` above the onboarding commit is the app's deployment history: every promotion and rollback, when it happened, which `main` commit it carried and what it blocked. It survives losing Postgres.

### Deployments, states and the queue

A promoted app's deployments use the existing kinds and states ([ADR 0002](0002-rollback-is-a-new-deployment.md)). `resolving` reads the candidate `main` commit and its tree and applies the block check ([ADR 0026](0026-promoted-app-versions-and-blocks.md)); `pinning` writes the promotion commit; `syncing` and `verifying` are unchanged. Queueing, batching (the newest candidate wins), urgent deploys, freeze locks, before gates, after gates, retries ([ADR 0017](0017-retry-before-rollback.md)) and automatic rollback ([ADR 0020](0020-automatic-rollback.md)) apply as for image apps. A manual deploy names a commit on `main`.

### Which changes promote

A merge to `main` is a candidate for a promoted app only when it changes a file in one of the app's paths. A webhook push is tracked for the app when the files it changes, from its `before` to its head, include a path of the app; a push that changes none of them creates no tracked commit and no deployment for that app, not even a skipped one. The poller hands in the head of `main` when the content of the app's paths there differs from what `deploy/<app>` carries and no open, queued or active deployment of the app already covers that content. When the file list is incomplete (GitHub returns at most 300 files), the push is tracked. Within the app's paths, the ignore paths of [ADR 0024](0024-skip-commits-that-change-nothing-deployable.md) apply: a candidate whose changes inside the paths all match them ends as a `skipped` deployment, compared against the content `deploy/<app>` carries.

Every source of the prod Application that reads the GitOps repository tracks `deploy/<app>`, including shared sources such as `kubernetes/app-baseline`, and its path is listed in `promote.paths`. Before writing a promotion commit, doorstep reads the Application and fails the deployment as permanent if a source from the GitOps repository tracks another revision or reads a path not covered by `promote.paths`. A change to a shared path is a candidate for every promoted app that lists it, and each promotes it on its own.

Two things in the GitOps repository stay outside `deploy/<app>` and reach the cluster from `main` without doorstep: the Application manifest itself (and any ApplicationSet that generates it), which names `deploy/<app>` and so cannot live under it, and content the app's manifests reference from outside its paths without being listed, such as a kustomize base under `../`. The latter is promoted with the whole tree whenever the app promotes, but a change to it alone does not start a promotion until its path is listed.

### Checks, commit statuses and GitHub deployments

The checks a candidate must pass are the GitOps repository's own CI on the `main` commit, named in `source.required_checks` as for any app. Gate statuses `doorstep/<app>/<phase>/<gate>` are posted on that `main` commit ([ADR 0014](0014-external-gates-and-commit-status-mirror.md)), never on the promotion commit, so the merged pull request shows how its promotion went. The context's app name keeps the statuses of several apps on one `main` commit apart, and the reserved `doorstep/` prefix keeps them out of every app's checks. GitHub deployments are created in the GitOps repository with environment = app name and `ref` = the promoted `main` commit.

### The Argo CD watcher

For a promoted app, the watcher considers the Application's sources whose repository is the GitOps repository and whose `targetRevision` is `deploy/<app>`. The deploy is reached when the revision Argo CD reports for them is exactly the promotion commit. The "revision contains the pin commit" rule is not used: on `deploy/<app>` a descendant of the promotion commit is a later promotion, a rollback or a write by someone else, none of which is this deployment's version. If the branch head moves past the promotion commit by a write doorstep did not make, the deploy is not reached and fails at its sync deadline with a reason naming the foreign head.

### Onboarding and leaving

When a promoted app is configured and `deploy/<app>` does not exist, doorstep creates it with `POST /git/refs` at the `main` commit the prod Application last synced, read from the Application's status, or at the head of `main` when the status names no commit of `main`. It writes no commit and records no deployment for this, so the app has no rollback target until its first promotion. The Application is then switched to `deploy/<app>` in the GitOps repository; Argo CD finds the same tree and changes nothing. An existing `deploy/<app>` is adopted as it is. When an app is removed from the configuration doorstep stops writing to its branch and leaves it in place; switching the Application back to `main` and deleting the branch are done in the GitOps repository.

## Options considered

### Where the prod version is held

#### A per-app deploy branch (chosen)

Pros:

- Merging to `main` stays the only approval, and Renovate's pull request is the whole change: doorstep edits no files, so Renovate keeps reading versions it wrote, in any format.
- Each app moves independently, so one app's freeze, failure or rollback does not hold others.
- One branch per app, written only by doorstep in normal operation, so writes never contend with merges to `main`.
- Argo CD supports a branch as `targetRevision` natively, with no plugin or generator.

Cons:

- One more branch per app in the GitOps repository, which cannot be protected on a plan without rulesets.
- The Application manifest must name the branch, and it lives on `main`, outside the branch.
- `main` no longer shows what runs; `deploy/<app>` does.

#### Pinning `targetRevision` to a SHA in a release file through the existing pin writer

Pros:

- Reuses the Contents API pin writer, commit and pull request modes and the trailers on `main` unchanged.
- History stays on `main`, where pin commits already are.

Cons:

- The Application manifest (or a values file feeding an ApplicationSet) becomes the pin file, so every promotion is a commit to `main` that changes an Application, applied by the app-of-apps, which then syncs the app: two syncs to watch per deploy.
- A promotion commit to `main` is itself a merge to `main`; intake has to recognise doorstep's own writes to avoid loops.
- An Application pinned to a SHA cannot have a second source tracking `main` without the same split problem.

#### A single prod branch fed by subtree copies

Pros:

- One branch for the whole cluster; every Application tracks it.

Cons:

- Promoting one app means building a tree that mixes that app's new paths with every other app's old paths, which the Contents API cannot do in one write and the Git Data API makes doorstep's own merge tool.
- Every promotion of every app contends on one branch head, so one app's write conflicts with another's.
- Rolling back one app means another synthetic tree, and the branch's tree no longer matches any `main` commit, so "what runs" cannot be compared with a merged commit.

#### A second, deployed GitOps repository

Pros:

- A clean separation between approved and deployed, and a repository that could have different access.

Cons:

- Doubles repositories, credentials, Argo CD repository secrets and Renovate configuration.
- Copying between repositories is the subtree problem across repositories.
- On the same GitHub plan the second repository cannot be protected either, so it adds no safety.

#### Candidate and deployed folders on `main`

Pros:

- No new refs; everything stays on `main` and in the Contents API.

Cons:

- Every promotion is a commit to `main` copying a folder, multi-file writes the Contents API cannot make atomically.
- Renovate would update the candidate folder while Argo CD reads the deployed one, so the repository layout changes for every managed app.
- Doubles the manifests in the working tree and in review.

### How the branch moves

#### A pointer force-moved to `main` commits

Pros:

- The simplest write: one ref update to the `main` commit's SHA, and Argo CD's revision is a `main` commit, so the watcher's existing rule applies.
- No synthetic commits.

Cons:

- A rollback moves the ref backwards, which is a force-push.
- The ref carries no history: once it moves, nothing in git says it pointed elsewhere, so promotions, rollbacks and blocks exist only in Postgres, losing the durability [ADR 0005](0005-pin-commits-and-trailers.md) and [ADR 0009](0009-blocks-in-postgres-mirrored-to-git.md) rely on.
- A force-move cannot be a compare-and-set against a concurrent writer without extra reads.

#### A pointer plus a tag per promotion

Pros:

- Keeps the simple ref move and records each promotion as a tag that names the `main` commit.

Cons:

- Rollback is still a force-push.
- Tags accumulate without bound and are as unprotectable as branches; a deleted tag erases history silently.
- Two writes per promotion that can half-succeed, and tags carry no `Doorstep-*` trailers without annotated tag objects, a third write path.

#### A pointer with Postgres-only history

Pros:

- No git-side record to keep consistent.

Cons:

- Losing Postgres loses what was deployed and blocked for every promoted app, and git no longer answers "what was running before this"; this contradicts ADR 0001's "git is the source of truth".

#### Forward-only promotion commits (chosen)

Pros:

- Never force-pushes: a rollback is a forward commit, as ADR 0001 decision 5 requires for every rollback.
- The branch log is a durable, ordered record with the same trailers as pin commits, readable with `git log` alone.
- `force: false` gives a fast-forward compare-and-set for free.
- The branch tree always equals a `main` commit's tree, so the running content compares cleanly with any merged commit.

Cons:

- A second GitHub write path (Git Data API: read ref, create commit, update ref) beside the Contents API, with its own retry rules.
- Argo CD's revision is a synthetic commit, not the merged one, so the watcher needs a different rule.
- The single-parent history is unrelated to `main` after the onboarding commit, so GitHub's compare of `deploy/<app>` with `main` is meaningless; the pending change is computed from the promoted `main` commit instead.

Parents were weighed too: adding the promoted `main` commit as a second parent would make GitHub's ancestry and compare views work, but a rollback commit would then still descend from the bad commit, so ancestry would claim content the tree no longer has. A single parent keeps the branch log equal to the deploy history.

### Sources outside the app's paths

#### Every GitOps source of the Application tracks the branch and is listed (chosen)

Pros:

- Everything the app reads from the GitOps repository moves through doorstep, so a change to a shared baseline (network policies, limits) is gated and rolled back per app.
- Checkable: doorstep reads the Application before promoting and refuses a source that would bypass it.

Cons:

- One merge to a shared path queues a promotion for every app that lists it.
- The Application manifest still lives on `main` and bypasses doorstep.

#### Shared sources keep tracking `main`

Pros:

- A baseline change reaches every app at once, in one sync per app, with no queue.

Cons:

- The baseline bypasses gates, locks and rollback, and a bad network policy breaks every app with nothing to roll it back.
- The Application mixes two revisions, so the watcher must tell its sources apart by more than the repository URL.

#### Watching the whole repository

Pros:

- No path configuration.

Cons:

- Every merge to `main` queues a promotion for every promoted app, most of them changing nothing the app reads.

### Which commit carries statuses and GitHub deployments

#### The promoted `main` commit (chosen)

Pros:

- The merged pull request and the `main` history show each app's gates and deployment next to CI.
- It is the commit operators know and the one checks ran on.

Cons:

- One `main` commit can carry statuses from many apps; the app name in the context keeps them apart.

#### The promotion commit

Pros:

- One app per commit.

Cons:

- Nobody looks at it: it belongs to no pull request, and CI does not run on it.

### The watcher rule

#### Exact match on the promotion commit (chosen)

Pros:

- No GitHub call while syncing, and no ambiguity: only this deployment's commit counts.
- A foreign write to the branch is noticed instead of being accepted as reached.

Cons:

- A write to the branch by someone else during a deploy fails the deploy at its deadline rather than at once.

#### "Revision contains the promotion commit"

Pros:

- The rule image apps use, unchanged.

Cons:

- On a forward-only branch every later commit contains this one, including a rollback that removed its content, so it would accept a revision that does not run this version.

#### Comparing the synced revision's tree with the promoted tree

Pros:

- Accepts any commit with the same content.

Cons:

- One tree read per revision change, and identical content from a foreign commit would hide that someone else wrote the branch.

### Bootstrapping the branch

#### doorstep creates it at what the Application last synced (chosen)

Pros:

- The branch starts at exactly what runs, so switching the Application to it changes nothing and the first promotion carries everything merged since.
- No manual git step to get wrong.

Cons:

- doorstep gains a ref-create write, and an app with no synced revision starts from the head of `main`.

#### The operator creates it by hand

Pros:

- No ref creation in doorstep.

Cons:

- An extra step per app, and a branch created at the wrong commit silently deploys or hides changes.

## Consequences

- Third-party apps get queueing, freeze locks, gates, retries, rollback and blocks without doorstep editing their manifests, and Renovate keeps working on any pin format.
- doorstep's writes to the GitOps repository grow from commits on its branch (and pull requests it merges) to promotion commits through the Git Data API on `deploy/*` branches and creating those branches. It still never writes to the cluster.
- A promoted app's deployments carry no image or digest. Read models, notifications and the UI show the promoted `main` commit and its pull request instead.
- `main` shows what is approved, `deploy/<app>` what is promoted. A merge whose promotion is blocked, frozen or failed is on `main` and not in the cluster, and the pending change for an app is its paths between the promoted `main` commit and the head of `main`.
- The Application manifests stay on `main`, so changes to them (sync options, inline Helm parameters, sources) reach the cluster without doorstep. App configuration belongs in the app's paths, not in its Application.
- Anyone with write access to the GitOps repository can move or rewrite `deploy/<app>`, and the repository cannot stop it. Its administrators and the installed Apps are accepted as the only writers; a foreign write is noticed by the watcher and by a head that does not carry doorstep's trailers, and a force-push can erase the branch's history.
- A broken Argo CD cannot apply the rollback of its own upgrade, since every rollback is a git write Argo CD must sync.
- The escape hatch when doorstep is down is a forward commit to `deploy/<app>` restoring an earlier tree, or switching the Application back to `main`. doorstep builds its next promotion on whatever head the branch has.
