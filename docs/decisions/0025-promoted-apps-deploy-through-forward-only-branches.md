# 0025: Promoted apps deploy through forward-only deploy branches

- Status: Accepted
- Date: 2026-12-11

## Context

doorstep deploys apps whose image it builds from a repository it follows: it resolves `image:<commit SHA>` and pins the digest in the GitOps repository ([ADR 0001](0001-go-and-core-design.md), [ADR 0005](0005-pin-commits-and-trailers.md)). Most of what runs in a small cluster is not built that way. Argo CD itself, kube-prometheus-stack, Traefik, cert-manager, CloudNativePG and apps such as ntfy are third-party software described entirely in the GitOps repository: a Helm chart version in `Chart.yaml` and `Chart.lock`, digests in chart values, or `image:tag@sha256:...` in raw manifests. Renovate proposes their updates as pull requests to the GitOps repository, and each update is reviewed and merged there. Some apps also run an image the GitOps repository builds itself, from a directory of build inputs that its CI builds and pushes on merge to `main`; such an image changes through a merge to the same repository. There is no other repository whose merges doorstep could follow.

Today those Applications track the GitOps repository's `main`, so a merge is live as soon as Argo CD syncs it, with no queue, freeze lock, gate, retry, rollback or block. Those updates need the same queue, gates and rollback as built apps, without giving up the principle that merge is the approval ([ADR 0001](0001-go-and-core-design.md)): merging an update to `main` approves it, and doorstep decides when it reaches the cluster.

Constraints:

- doorstep never writes deployment state to the cluster or triggers a sync ([ADR 0001](0001-go-and-core-design.md), decision 2). What a prod Application runs can only change through git.
- The GitOps repository may be a private repository on a GitHub plan without rulesets or branch protection. Nothing in it, `main` or any other ref, can be restricted to the doorstep App, so the design cannot depend on protection. Its administrators and the installed GitHub Apps are its only writers.
- Git history is the audit record of what was deployed, what each rollback reverted and which versions are blocked: pin commits carry it in trailers ([ADR 0005](0005-pin-commits-and-trailers.md), [ADR 0009](0009-blocks-in-postgres-mirrored-to-git.md)), and doorstep does not rebuild an image app's state from them ([ADR 0001](0001-go-and-core-design.md), decision 3). Apps without pin commits need the same record.
- The doorstep App holds *Contents* write on the GitOps repository but not *Workflows*, and GitHub refuses a ref update by an App that brings in changes to workflow files without it. Pushes made with an App's installation token trigger GitHub Actions.
- An Application can read several sources. In a typical layout every app under `kubernetes/apps/` has `kubernetes/app-baseline` as a second source, and kube-prometheus-stack reads `kubernetes/monitoring/alerting` beside its chart. The Application manifests themselves live on `main` and are applied by an app-of-apps.
- For an image app, the Argo CD watcher treats a deploy as reached when the Application's synced revision is the pin commit or a commit that contains it.

Apps built from a repository doorstep follows are outside this decision. They keep their own repository as the trigger and pin digests to the GitOps branch as today; a deploy branch exists only because promoted apps have no other repository doorstep manages.

## Decision

### Promoted apps

A promoted app is configured with `promote.paths`, one or more directories or files in the GitOps repository, and without `image`, `pin` or `deploy.mode`. Its `source.repo` and `source.branch` are the GitOps repository and the branch whose merges approve changes (`main`). `source.required_checks`, `source.ignore_paths`, `source.default_ignore_paths`, `source.statuses` and `source.deployments` keep their meaning, applied to that repository. A pin file of an image app may not lie inside any promoted app's paths; promoted apps may share paths with each other.

The prod Application of a promoted app tracks the branch `deploy/<app>` instead of `main`. The name is fixed. doorstep never merges pull requests for these apps and edits no file other than the image pins below; it writes commits to `deploy/<app>`. Apps doorstep does not manage keep tracking `main`.

A promoted app with no Application, such as a Docker Compose stack on a host outside the cluster, is synced by a GitHub check run instead (`promote.sync.check`, [ADR 0028](0028-promoted-compose-stacks-converge-from-their-deploy-branch.md)): the GitOps repository's CI applies each push to `deploy/<app>`, and doorstep reads the apply job's check run on the promotion commit. Everything in this ADR applies to such an app except what reads the Application: the source check, the watcher below, onboarding at the synced revision and the tracking window, retries, and the gates and staging that read Argo CD. ADR 0028 replaces those for it, and there a rollback always writes a commit.

### Promotion commits on a forward-only branch

Each promotion is one commit on `deploy/<app>`:

- its tree is the tree of the promoted `main` commit, the whole repository and not only the app's paths, except `.github/workflows`, which is carried unchanged from the previous head of `deploy/<app>`;
- its only parent is the previous head of `deploy/<app>`;
- its subject is `promote(<app>): <owner/repo>@<12 hex>` for a deploy and `rollback(<app>): <owner/repo>@<12 hex>` for a rollback, naming the `main` commit whose tree it carries;
- its first sentence names the deployment by its per-app number without `#` (`Promote <owner/repo>@<sha> to ntfy as deployment 7.`), and a rollback also the number it reverts;
- its last paragraph holds trailers in the order of [ADR 0005](0005-pin-commits-and-trailers.md): `Doorstep-App`, `Doorstep-Deployment` (the global id), `Doorstep-Kind`, `Doorstep-App-Commit` (`owner/repo@<sha>` of the promoted `main` commit), `Doorstep-Rollback-Of`, `Doorstep-Block` and `Doorstep-Unblock` (repeated, with values of the form `owner/repo@<sha>`, see [ADR 0026](0026-promoted-app-versions-and-blocks.md)), `Doorstep-URL`. `Doorstep-Image`, `Doorstep-Digest` and `Doorstep-Previous-Digest` are absent; the previous version is the parent commit's `Doorstep-App-Commit`, and images pinned in the promotion are named in its body.

Carrying `.github/workflows` forward means no doorstep write to `deploy/<app>` ever changes a workflow file. GitHub refuses a ref update by a GitHub App that brings in workflow file changes unless the App holds the *Workflows* permission, which doorstep does not ask for. Argo CD never reads `.github/workflows`, and `promote.paths` may not include it.

doorstep writes the commit through the Git Data API: read the head of `deploy/<app>`, create the commit with that head as parent, then update the ref with `force: false`. The fast-forward-only update is the compare-and-set: if the branch moved since it was read, GitHub refuses the update. Before every attempt (the first, and each retry after a refusal, a timeout or a crash) doorstep reads the head and checks whether it is already this deployment's commit: its `Doorstep-Deployment` and `Doorstep-App-Commit` trailers match the deployment and its committer time is not earlier than the deployment's move to `pinning`, so a commit from before a database restore that reused the deployment id does not match. If it is, the commit was written and the attempt ends. Otherwise doorstep builds on the head it read, unless that head is foreign (see below), a bounded number of times. A commit left unreferenced by a failed attempt is harmless. doorstep never force-pushes `deploy/<app>` and never deletes it.

A rollback is another forward commit whose tree is the rollback target's promoted `main` tree, built the same way. For an Argo CD-synced app, a rollback whose target tree equals the current head's tree writes no commit, as a pin rollback to an already pinned digest writes none ([ADR 0005](0005-pin-commits-and-trailers.md)), and waits for the head it found instead. Pending `Doorstep-Block` and `Doorstep-Unblock` trailers ride on the app's next promotion commit, with no empty commits ([ADR 0009](0009-blocks-in-postgres-mirrored-to-git.md)).

### Images the GitOps repository builds

A promoted app lists the images the GitOps repository builds for it under `promote.images`: for each, the image repository, the paths of its build inputs, one or more pin targets inside `promote.paths` (a kustomize `images` entry or a YAML value, as for an image app, [ADR 0005](0005-pin-commits-and-trailers.md)) and how long to wait for the image. All pins of a file are applied to one copy of it, and its version blanks every pinned value. Promoted apps whose paths share the pin files may declare the identical image: each pins the same digest, since the digest is a function of the merge, the pins on `main` are written once, and a rollback of one of them does not write `main`, which keeps the digest the others run. The build paths are part of the app's paths, so a merge that changes them is a candidate and a block can hold them; they may not cover a pin file.

The digest a promotion pins is a function of the promoted `main` commit and what `deploy/<app>` runs, computed again at each step rather than stored:

- when no file under the image's build paths differs between the promoted commit's tree and the head of `deploy/<app>`, the digest pinned on `deploy/<app>` is carried, with no registry call;
- otherwise the tag is the newest commit at or before the promoted commit that changed a file under the build paths, as the commits list of GitHub reports it per path, and the digest is what the registry returns for that tag. The repository's CI pushes that tag for every push that changes the build inputs. A tag not yet in the registry keeps the deployment in `resolving` until the image's timeout, and then fails it;
- a rollback whose image is not carried takes the digest its target's promotion commit pinned, found in the branch log below; only a target that log does not hold falls back to the tag;
- when no commit changed the build paths, or for a rollback whose tag is no longer in the registry, the digest the promoted commit's own tree pins is used, which is what ran before doorstep pinned the image.

A full commit SHA tag is pushed once, by the repository's CI, so computing it again gives the same digest. While a promotion waits for its images, other errors in `resolving` are retried for the longest `resolve_timeout` of its images, not the shorter default. Pin commits on `main` carry `Doorstep-Digest`, which promotion commits never do, so the branch log and the head check never read one as a promotion.

The promotion commit's tree is the promoted `main` commit's tree with each pin set, and its body names each pinned `repository@digest`. After writing it, doorstep writes the same pins to `main` as ordinary pin commits with the trailers of [ADR 0005](0005-pin-commits-and-trailers.md), so `main` shows what runs; a rollback does the same with the target's digests. A failed write to `main` is logged and does not fail the deployment, and the next promotion writes it again. A pin file's version is its content with the pinned value replaced by a fixed placeholder ([ADR 0026](0026-promoted-app-versions-and-blocks.md)), so the pin commit on `main` changes no version and is never a candidate, and a hand edit of a digest alone is not deployed. With staging enabled, the staging file of such an app lists the images and digests the promotion will pin ([ADR 0027](0027-ephemeral-staging-before-the-prod-pin.md)), computed the same way.

### The branch log and losing Postgres

`git log deploy/<app>` above the onboarding commit is the app's deployment history: every promotion and rollback, when it happened, which `main` commit it carried and what it blocked. For image apps trailers are an audit record only ([ADR 0001](0001-go-and-core-design.md), decision 3). For promoted apps blocks are rebuilt from the log: when doorstep finds `deploy/<app>` and Postgres records no rebuild of the app's blocks (a new database, or a restore from before the app was onboarded), it reads the branch log and recreates every block whose latest `Doorstep-Block` value has no later `Doorstep-Unblock` and whose commit Postgres holds no block for, audited as `system:doorstep`, then records the rebuild, before it tracks any candidate for the app. Only promotion and rollback commits doorstep wrote for the app count, and the rebuild is recorded explicitly rather than inferred from the app's history, so an operator's block or deploy made before it does not stop it. A rolled-back promoted app runs content that `main` still differs from on purpose, so without its blocks the first comparison after a restore would promote the rolled-back change again with no new merge. An image app needs a new commit before anything redeploys, so its trailers stay audit-only. Nothing else is rebuilt: history, gate results and rollback targets start empty, and candidacy compares with the content `deploy/<app>` carries.

### Deployments, states and the queue

A promoted app's deployments use the existing kinds and states ([ADR 0002](0002-rollback-is-a-new-deployment.md)). `resolving` reads the candidate `main` commit and its tree and applies the block check ([ADR 0026](0026-promoted-app-versions-and-blocks.md)); `pinning` writes the promotion commit; `syncing` and `verifying` are unchanged. With staging enabled, a deploy goes `resolving → staging → pinning`: the staging candidate is the merged `main` commit, rendered from the GitOps repository at that commit into a temporary namespace, and the promotion commit is written only after staging passes ([ADR 0027](0027-ephemeral-staging-before-the-prod-pin.md), decision 1). Staging stays opt-in, and cluster-scoped promoted apps leave it off. Queueing, batching (the newest candidate wins), urgent deploys, freeze locks, before gates, after gates, retries ([ADR 0017](0017-retry-before-rollback.md)) and automatic rollback ([ADR 0020](0020-automatic-rollback.md)) apply as for image apps, except that a check-synced app is never retried and its rollback eligibility follows [ADR 0028](0028-promoted-compose-stacks-converge-from-their-deploy-branch.md). So does flagging a release that cannot be rolled back safely (`migrations`, [ADR 0015](0015-migration-aware-releases.md)), for upgrades that change CRDs or migrate an operator's or Argo CD's state: the paths and the commits whose trailer or label counts are limited to those that change the app's paths, and a flagged promotion needs a confirmed rollback, is never rolled back automatically, and runs a `when: migration` backup gate. A manual deploy names a commit on `main`.

### Promotion order across apps

Each promoted app moves on its own, but some must take a merge in order: a controller that deletes or refuses resources of another minor version has to run the new version before the resources it manages are promoted, or their promotion fails and needs redeploying by hand. `promote.after` lists other promoted apps of the same `source.repo` and `source.branch` (at most 10); configuration validation refuses an unknown or non-promoted app, the app itself, and cycles. For a deploy of commit `C` of such an app (the dependent), the named apps' promotions of `C` are found from Postgres alone: each named app's tracked commit and deploy-kind deployments of `C`, followed through supersession (a superseded tracked commit to the one that replaced it, an enqueued one to its deployment, a superseded deployment to its `superseded_by_id`), because a superseding promotion carries the superseded change.

- While any of them is queued or in flight, the dependent is held in `queued`. A dependent's merge deploy is also held, without that promotion deciding its outcome, while a named app has a promotion of an earlier merge queued or in flight, or tracked but not yet queued (within the timeout below): the dependent's commit carries every earlier change of its own app, so it must not overtake a named promotion it may depend on, even when intake did not make its commit a candidate for the named app. The hold is a claim rule, like apps that share an Application ([ADR 0003](0003-queue-batching-and-urgent.md), decision 7): the claim transaction evaluates it for the deployment that would run after batching and, if held, rolls back and skips the app, so a held dependent costs no worker, holds no other app and starts as soon as the named promotion ends and its queue entry is deleted.
- While a named app's tracked commit of `C` is open (checks pending or failing, or a block holding it), the dependent is held at most `promote.after_timeout` (default one hour) from its own creation. A queued or running named promotion is waited for without a limit: it always ends, and what holds it (a freeze, a `schedule` gate) is visible on it.
- Once nothing is held, the newest finished named promotion decides: `succeeded` or `skipped` lets the dependent start; `failed` (with or without an automatic rollback) or `cancelled` fails it. The engine re-evaluates the same rule when it admits the deployment, before its before gates, and a refusal or the timeout moves it `queued → failed` with class `configuration` and a reason naming the named app's deployment. Nothing was written, so it is never rolled back. A commit that changes nothing a named app runs has no tracked commit or deployment for it, and the dependent does not wait.
- Intake makes "nothing queued" safe to read: it tracks a push for the named apps before their dependents, and leaves a dependent untracked for that push when a named app's candidacy or tracking fails, so the poller hands the head in again. A dependent's deployment therefore never exists before a named app's tracked commit of the same commit would.
- Only `deploy` deployments wait; rollbacks never do. A merge's deployment waits even when it is made urgent. A deploy requested through the API ([ADR 0019](0019-manual-deploys-and-cancellation.md)) waits only for a named promotion of exactly the same commit, not followed to a newer one, that is queued, in flight, open at intake or ended after the request; an outcome from before the request does not count, so an older commit can be redeployed whatever its named apps did with it then.
- The queue, the deployment and the API show the hold as the wait reason `promote_after`, naming the app and its deployment, or the app, the commit and when the wait gives up. The GitHub deployment of the dependent stays `queued` while it waits.

### Which changes promote

The version of a promoted app is the content of its paths without the files that match its ignore paths ([ADR 0024](0024-skip-commits-that-change-nothing-deployable.md), [ADR 0026](0026-promoted-app-versions-and-blocks.md)). Candidacy is decided against what `deploy/<app>` carries, not against the push's `before`: a `main` commit is a candidate for the app when its version differs from the version of the `main` commit `deploy/<app>` carries (the head's `Doorstep-App-Commit`, or the onboarding commit). doorstep reads the difference with one compare between those two `main` commits, filtered to the app's paths and memoised per pair. A commit whose version equals the carried one creates no tracked commit and no deployment for the app, not even a skipped one, so merges elsewhere in the repository and documentation-only changes inside the paths leave no rows; such changes ship with the app's next promotion. The exception is a commit that lands while the app has an open tracked commit or an unfinished deployment: it is a candidate whatever its version, so a revert on `main` supersedes the change it reverts, or queues behind its deployment, and the claim-time check ends it as `skipped` or promotes the revert. An incomplete file list (GitHub returns at most 300 files) or a compare error makes the commit a candidate.

Intake then treats a candidate like any tracked commit ([ADR 0010](0010-webhooks-and-polling-safety-net.md)): it is recorded while it is the head of `main`, and a newer candidate supersedes it. Because every candidate is compared with what is promoted rather than with its parent, the newest one carries every earlier unpromoted change, and a merge that changes nothing in the paths while an earlier path change waits is itself a candidate and replaces it. Intake also applies the content block check of [ADR 0026](0026-promoted-app-versions-and-blocks.md) in its settle transaction, as it does for commit blocks: a blocked candidate stays tracked and is not enqueued. The poller keeps ADR 0010's rule and hands in the head of `main` unless intake already tracks it; for a promoted app it hands it in only when it is a candidate, so each head is handed in at most once, and the comparison costs one GitHub call per new pair of `main` head and promoted commit. At claim time, a queued candidate whose version equals what `deploy/<app>` carries by then, because an earlier promotion already took the change, ends as a `skipped` deployment ([ADR 0024](0024-skip-commits-that-change-nothing-deployable.md), decision 7).

### Sources the Application reads

Every source of the prod Application is the GitOps repository and tracks `deploy/<app>`, including shared sources such as `kubernetes/app-baseline` and `ref:` sources used for Helm value files. Every path it reads is covered by `promote.paths`: each source's `path`, and each `$<ref>/...` file in a source's `helm.valueFiles`. Before writing a promotion commit, doorstep reads the Application and fails the deployment as permanent if a source tracks another revision, reads a path not covered, or comes from anywhere other than the GitOps repository. A chart from a Helm repository, an OCI registry or another git repository keeps its version in the Application manifest on `main`, where a version bump would bypass doorstep, so such an Application cannot be a promoted app. A change to a shared path is a candidate for every promoted app that lists it, and each promotes it on its own.

Two things in the GitOps repository stay outside `deploy/<app>` and reach the cluster from `main` without doorstep: the Application manifest itself (and any ApplicationSet that generates it), which names `deploy/<app>` and so cannot live under it, and content the app's manifests reference from outside its paths without being listed, such as a kustomize base under `../`. The latter is promoted with the whole tree whenever the app promotes, but a change to it alone does not start a promotion until its path is listed.

### Checks, commit statuses and GitHub deployments

The checks a candidate must pass are the GitOps repository's own CI on the `main` commit, named in `source.required_checks` as for any app. Gate statuses `doorstep/<app>/<phase>/<gate>` are posted on that `main` commit ([ADR 0014](0014-external-gates-and-commit-status-mirror.md)), never on the promotion commit, so the merged pull request shows how its promotion went. The context's app name keeps the statuses of several apps on one `main` commit apart, and the reserved `doorstep/` prefix keeps them out of every app's checks. GitHub deployments are created in the GitOps repository with environment = app name and `ref` = the promoted `main` commit.

### The Argo CD watcher

For an Argo CD-synced promoted app, the watcher considers the Application's sources whose `targetRevision` is `deploy/<app>`. The deploy is reached when the revision Argo CD reports for them is exactly the deployment's promotion commit or, for a rollback that wrote no commit, the head it found. The "revision contains the pin commit" rule is not used: on `deploy/<app>` a descendant of the promotion commit is a later promotion, a rollback or a write by someone else, none of which is this deployment's version. If the branch head moves past the promotion commit by a write doorstep did not make, the deploy is not reached and fails at its sync deadline with a reason naming the foreign head.

### Writes doorstep did not make

A head of `deploy/<app>` that is neither a commit doorstep wrote nor the onboarding commit is foreign: an operator's escape hatch, or a write by another App. Promotions and automatic rollbacks never build on a foreign head; they fail as needing attention (`engine.ErrNeedsAttention`) with a reason naming it, so a hotfix pushed to the branch is not overwritten unseen. A deploy or rollback an operator requests builds on it. The next promotion's tree is again a `main` tree, so an escape hatch lasts only until then unless the same change is also on `main`.

### Onboarding and leaving

When an Argo CD-synced promoted app is configured and `deploy/<app>` does not exist, doorstep creates it with `POST /git/refs` at the `main` commit the prod Application last synced, read from the Application's status, or at the head of `main` when the status names no commit of `main`. The new ref points at an existing commit and brings in no new commits.

Until doorstep observes that the Application's sources track `deploy/<app>`, it queues no promotions for the app and keeps the branch level with what runs: whenever the Application syncs a newer `main` commit, doorstep writes a commit with subject `track(<app>): <owner/repo>@<12 hex>`, that commit's tree (with `.github/workflows` carried forward) and the `Doorstep-App` and `Doorstep-App-Commit` trailers. Merges to the app's paths in that window reach the cluster from `main` as before, and when the switch lands Argo CD finds the content it already runs. The newest commit written before the switch is the onboarding commit, the first baseline for candidacy. No deployment is recorded for any of it, so the app has no rollback target until its first promotion. A merge that lands between doorstep's last observation and the switch can be undone in the cluster by the switch; it is then a candidate and is promoted through the queue: the poller hands the head of `main` in once the switch is observed, and with polling disabled the onboarding pass hands it in.

An existing `deploy/<app>` is adopted as it is. When an app is removed from the configuration doorstep stops writing to its branch and leaves it in place; switching the Application back to `main` and deleting the branch are done in the GitOps repository.

### Acceptance

Promoted apps are accepted, as the MVP was in [ADR 0021](0021-mvp-acceptance-evidence.md), on hermetic tests of each path through real Postgres and the GitHub and Argo CD fakes, and on real deploys in a production cluster. Promotions merged to `main` succeeded through `deploy/<app>` for third-party infrastructure (ingress controllers, a certificate manager, the monitoring stack and a GPU device plugin) and for a Docker Compose stack synced by a check run; further apps, among them a database operator, storage drivers and Argo CD itself, were onboarded onto their deploy branches. The failure paths are proven by failures met in the course of operation, listed under Acceptance evidence. Two of them come from deploys of doorstep itself, an image app, through code promoted apps share. The one change broken on purpose was made where staging stops it before production; no promoted-app update was broken on purpose. Updates proposed by a dependency bot are not part of the evidence; that path is tracked separately.

## Acceptance evidence

| Path | Real deploy | Proving tests |
| --- | --- | --- |
| A merge to `main` is promoted through `deploy/<app>`, passes the after gates and succeeds | Promotions of each kind of app above, gated by health, soak, Prometheus and job gates, with the GitHub deployment on the merged `main` commit ending `success` | `TestEnginePromotesMergesThroughTheDeployBranch` in `internal/cli/promote_integration_test.go` |
| A failed after gate rolls back with a forward commit and blocks the change | A GPU device plugin's new job gate failed on its first run because its check script misread the device environment. The PostSync hook failed the sync, doorstep rolled back automatically, and the running plugin was unchanged. A corrected check was merged, promoted and passed every gate. | `TestEngineRollsBackAPromotedAppAndBlocksTheChange` in `internal/cli/promote_rollback_integration_test.go` |
| A change Argo CD does not sync cannot be judged by a job gate | An ingress controller's promotion whose only change was a PostSync hook got no sync operation, since Argo CD leaves hooks out of its diff. The job gate waited until its timeout, failed as the version and the deployment was rolled back automatically. Since then such a gate fails at once as `no_sync`, class `configuration`, with no rollback and no block ([ADR 0016](0016-validation-job-gate.md)). | `TestJobGateSyncedWithoutOperation` in `internal/gates/job_test.go` |
| A check-synced app is judged by its apply check run ([ADR 0028](0028-promoted-compose-stacks-converge-from-their-deploy-branch.md)) | A Compose stack's first promotion: the apply job hit a locking bug in the GitOps repository's workflow and cancelled itself having applied nothing, and the deployment ended `no_check_run`, class `transient`, not eligible for rollback. Once the workflow was fixed, a fresh promotion of the same change succeeded, with the apply check run and a Prometheus after gate passing. | `TestEnginePromotesACheckSyncedAppWithoutAnApplication` in `internal/cli/checksync_integration_test.go`, `TestPolicyNeverRetriesCheckRunFailures` in `internal/retry/policy_test.go` |
| A broken candidate fails in staging and is never pinned ([ADR 0027](0027-ephemeral-staging-before-the-prod-pin.md)) | A live test on doorstep's own deploy, an image app: a commit whose staged copy exits at startup failed in staging, production was not pinned, and the revert deployed. No promoted app has failed in staging for real; the cluster-scoped promoted apps above run without staging. | `TestEngineFailsAPromotedAppInStagingWithoutPromoting` in `internal/cli/staging_integration_test.go` |
| An outage between Argo CD and the repository is not a fault of the version ([ADR 0017](0017-retry-before-rollback.md)) | A loss of the cluster's route to GitHub during a deploy of doorstep itself, an image app, made the sync waits fail. They were counted against the retry budget, so the healthy version was rolled back and blocked, and the rollback itself needed the same unreachable repository. Since then such attempts end `repository_unreachable`, class `transient`, uncounted, and the gates wait the outage out. | `TestRepositoryUnreachable` in `internal/argocd/unreachable_test.go`, `TestHandleCountsAttemptsLostToAnUnreachableRepository` in `internal/engine/retry_test.go`, `TestAfterGatesWaitOutAnUnreachableRepository` in `internal/gates/outage_test.go` |

Every failure in the table ended without a broken version left running: the bad gate and the hook-only change were rolled back to content that had passed, the cancelled apply changed nothing, and the staged failure never reached production. The outage and the hook-only change exposed two defects, both a rollback where none was due, and the behaviour described above replaced them.

## Options considered

### Where the prod version is held

#### A per-app deploy branch (chosen)

Pros:

- Merging to `main` stays the only approval, and Renovate's pull request is the whole change: doorstep edits no files, so Renovate keeps reading versions it wrote, in any format.
- Each app moves independently, so one app's freeze, failure or rollback does not hold others, unless it opts into waiting for them with `promote.after`.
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
- Moving the ref to a `main` commit that changed workflow files needs the *Workflows* permission.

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
- The branch log is an ordered record with the same trailers as pin commits, readable with `git log` alone, and blocks can be rebuilt from it after losing Postgres.
- `force: false` gives a fast-forward compare-and-set for free.
- Outside `.github/workflows` the branch tree always equals a `main` commit's tree, so the running content compares cleanly with any merged commit.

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

### Images the GitOps repository builds

#### The promoted app pins its images (chosen)

Pros:

- One merge, one deployment: the image and the manifests that run it move together, through the app's own queue, gates, rollback and blocks.
- The pin is a function of the promoted commit, so nothing can race it, and the pin commit on `main` is recognised by its unchanged version rather than by a separate loop guard.

Cons:

- doorstep edits a file on `main` for a promoted app, which it otherwise never does.
- Each step computes the digest again, one registry call per changed image.

#### A separate image app per image, handing its pin to the promoted app

Configured with a path filter for the build inputs and a reference to the promoted app that owns the pin file.

Pros:

- Reuses the image app's resolve-and-pin path as it is.

Cons:

- One change becomes two deployments of two apps, joined by a cross-app wait whose outcome decides the first app's result.
- Needs a path filter, a loop guard against its own pin commits and a way to name another app's promotion as its deploy.

#### Promoting the pin commit on `main`

Pros:

- The deploy branch keeps carrying an unmodified `main` tree.

Cons:

- The pin commit lands after the merge, so its tree carries every unrelated merge in between, and its own checks must pass before it promotes.

#### Pinning only on `deploy/<app>`

Pros:

- No write to `main`.

Cons:

- `main` keeps a stale digest forever, which misleads anyone reading or editing the manifests.

#### Storing the resolved digests

Pros:

- No registry call after `resolving`.

Cons:

- Needs a new column or event payload for a list of digests per deployment, for a value a full commit SHA tag already fixes.

### Workflow files on deploy branches

#### Carry `.github/workflows` forward from the previous head (chosen)

Pros:

- No doorstep write changes a workflow file, so the App needs no *Workflows* permission and cannot be used to change what Actions runs.
- Argo CD reads nothing under `.github/workflows`, so what runs is unaffected.

Cons:

- The deploy tree equals a `main` tree everywhere except one directory, which every comparison has to know about.
- Workflow definitions on `deploy/<app>` stay as they were at onboarding, so an `on: push` workflow without a branch filter runs its old definition on every promotion.

#### Grant the App *Workflows* write

Pros:

- The deploy tree is exactly the `main` tree.

Cons:

- Widens what doorstep may write: an App that can change workflow files can make Actions run arbitrary code with the repository's secrets, which ADR 0001's short list of write targets exists to rule out.
- Every installation with promoted apps needs one more permission.

#### Refuse a promotion that changes workflow files

Pros:

- Keeps the exact tree and the narrow permissions.

Cons:

- Every merge that touches CI stops every promoted app until a person acts, and nothing a person can do short of granting the permission unblocks it.

### Deciding which commits are candidates

#### Against what `deploy/<app>` carries (chosen)

Pros:

- The newest candidate always carries every unpromoted change, so superseding older commits, out-of-order webhooks or a disabled poller cannot lose a path change.
- The same comparison serves webhooks, the poller, the claim-time skip and the version identity of [ADR 0026](0026-promoted-app-versions-and-blocks.md).

Cons:

- While a change waits or is blocked, every merge to `main` is a candidate for the app, so busy periods produce more tracked commits (batched and superseded as usual, or held quietly at intake when blocked).
- One compare per new pair of `main` commit and promoted commit per app.

#### Against the push's `before`

Pros:

- Only merges that touch the paths create rows.

Cons:

- A path change followed by an unrelated merge before it settles is superseded by a commit that creates no row, and nothing is tracked; with the poller off the change is never promoted.
- A late webhook for the path change is dropped because it is no longer the head.

### Ordering promotions across apps

#### A claim-time hold with a verdict at admission (chosen)

Pros:

- The order is derived from deployment and tracked-commit rows on every claim, so it survives restarts, lease takeovers and several replicas with no extra state.
- A held dependent occupies no worker and blocks no other app; the named app never waits for its dependent, so ordering cannot deadlock once cycles are refused.
- The existing wait reasons carry it to the UI, CLI and API.

Cons:

- One recursive query per claim pass while a dependent is at the head of its queue.
- Replicas running different configurations during a rolling update can order differently until the rollout ends.

#### Requeueing from the admit step alone

Pros:

- No change to the claim.

Cons:

- Every wait is a claim, a release and a lease every few seconds, each counted as an attempt, and the dependent starts only at its next poll after the named app ends.
- The queue cannot show why the deployment waits without the same query.

#### Promoting several apps as one deployment

Pros:

- One deployment, one set of gates, and an all-or-nothing outcome.

Cons:

- Breaks one Application and one deploy branch per deployment, which the watcher, rollback, blocks and the branch log rely on; rolling back one app would roll back the group.

#### Ordering by separate merges

Pros:

- Nothing to build: merge the controller first, the resources after its promotion succeeds.

Cons:

- A dependency bot proposes one pull request for both, and a person has to watch the first promotion before merging the second.

#### Failing the dependent at once when a named app's promotion is not queued

Pros:

- No timeout to configure.

Cons:

- A named app's required checks often finish after the dependent's, so the dependent would fail on most merges.

#### A class of its own for the refusal

Pros:

- Separates "another app failed" from configuration errors in metrics and notifications.

Cons:

- A new class everywhere classes are listed, for a failure that behaves exactly like `configuration`: never retried, never rolled back, fixed by a person and redeployed.

### The branch log after losing Postgres

#### Rebuild promoted apps' blocks from the log (chosen)

Pros:

- A restore cannot re-promote a rolled-back change: the block comes back before any candidate is tracked.
- The log already carries every block and unblock; the file list is recomputed from git ([ADR 0026](0026-promoted-app-versions-and-blocks.md)).

Cons:

- An exception to "doorstep does not rebuild state from trailers", limited to one table and one app kind.
- A block cleared in Postgres whose unblock had not yet reached git comes back after a restore, so an operator clears it again.

#### Treat the log as audit-only

Pros:

- Matches image apps exactly; no rebuild code.

Cons:

- The first comparison after a restore promotes every rolled-back change again, unattended, because the deploy branch differs from `main` by design after a rollback.

### Writes doorstep did not make

#### Automatic writes refuse a foreign head (chosen)

Pros:

- A hotfix pushed to the branch while doorstep is down or mid-deploy is not discarded by the next promotion or an automatic rollback without a person seeing it.

Cons:

- Promotions of the app stop until an operator requests a deploy or rollback, even when the foreign write was harmless.

#### Build on any head

Pros:

- No manual step after an escape hatch.

Cons:

- The next promotion silently replaces the hotfix with a `main` tree, and an automatic rollback after a deploy the hotfix failed does the same.

### Bootstrapping the branch

#### doorstep creates it at what the Application last synced and keeps it level until the switch (chosen)

Pros:

- The branch carries exactly what runs when the Application is switched, however long the gap between configuring doorstep and merging the switch, so the switch changes nothing.
- No manual git step to get wrong.

Cons:

- doorstep gains a ref-create write and a third kind of commit on the branch (`track`), written before the app is promoted.
- A merge that lands after doorstep's last observation and before the switch is briefly undone in the cluster and then promoted through the queue.

#### doorstep creates it at what the Application last synced, once

Pros:

- One write, no tracking commits.

Cons:

- Merges to the app's paths between creating the branch and the switch reach the cluster from `main`, and the switch then rolls them back silently.

#### The operator creates it by hand

Pros:

- No ref creation in doorstep.

Cons:

- An extra step per app, and a branch created at the wrong commit silently deploys or hides changes.

### Proving the failure paths

#### Failures met in real promotions (chosen)

Pros:

- Each failure came from a real change against real Argo CD, GitHub and CI, including the two defects no staged failure was designed to find.
- No change is merged only to break production; the one deliberate break was a candidate that staging stopped.

Cons:

- The evidence covers the failures that happened. A path no real promotion has failed yet, such as a promoted app's staging failure or a flagged upgrade's confirmed rollback, rests on its hermetic tests alone.

#### A deliberately bad update per app

Pros:

- Every app's rollback and block is exercised on purpose, on a schedule.

Cons:

- Each one is a merged change built to break a production component, several of them cluster-scoped with no staging to stop it, and it repeats what the real failures already proved.

## Consequences

- Third-party apps get queueing, freeze locks, gates, retries, rollback and blocks without doorstep editing their manifests, and Renovate keeps working on any pin format.
- A namespaced promoted app can also run its merged `main` commit in a staging namespace before `deploy/<app>` moves ([ADR 0027](0027-ephemeral-staging-before-the-prod-pin.md)). The staging Application reads a fixed `main` commit rather than `deploy/<app>`; that is the one Application of the app that does, and it never serves production. CRDs, operators and other cluster-scoped promoted apps reach production without staging.
- doorstep's writes to the GitOps repository grow from commits on its branch (and pull requests it merges) to commits through the Git Data API on `deploy/*` branches and creating those branches, with the same *Contents* permission and without *Workflows*. It still never writes deployment state to the cluster.
- A promoted app's deployments carry no image or digest of their own; the digests of `promote.images` are named in the `resolving` transition and the promotion commit. Read models, notifications and the UI show the promoted `main` commit and its pull request instead. Retry evidence keyed on digests ([ADR 0017](0017-retry-before-rollback.md), decision 7) has no previous digest to compare with, so crash loops and OOM kills of promoted apps are judged by the distinct-nodes rule or retried as unknown.
- `main` shows what is approved, `deploy/<app>` what is promoted. A merge whose promotion is blocked, frozen or failed is on `main` and not in the cluster, and the pending change for an app is its paths between the promoted `main` commit and the head of `main`.
- The Application manifests stay on `main`, so changes to them (sync options, inline Helm parameters, sources) reach the cluster without doorstep. App configuration belongs in the app's paths, not in its Application, and Applications that take a chart from a Helm repository cannot be promoted apps.
- Commits doorstep writes with its installation token trigger GitHub Actions. Every promotion runs any `on: push` workflow in the GitOps repository that does not filter branches, using the workflow definitions frozen on `deploy/<app>`; GitOps repository workflows filter on `main`. GitHub deployments in the GitOps repository likewise trigger its `on: deployment` workflows unless `source.deployments` is `false`.
- Anyone with write access to the GitOps repository can move or rewrite `deploy/<app>`, and the repository cannot stop it. Its administrators and the installed Apps are accepted as the only writers; a foreign head stops automatic promotions until an operator acts, and a force-push can erase the branch's history.
- After losing Postgres, promoted apps keep their blocks but lose their history and rollback targets until they promote again.
- With `promote.after`, a merge that fails for a named app also fails its dependents without changing them, and they are redeployed by hand or by the next merge that changes them. A named app frozen or held by a gate holds its dependents too, with no time limit.
- A broken Argo CD cannot apply the rollback of its own upgrade, since every rollback is a git write Argo CD must sync.
- Argo CD managing its own install is an ordinary promoted app, with no refusal, flag or extra window. doorstep reads the Application through the Kubernetes API, so a restarting controller shows as a revision not yet reached, bounded by `argocd.sync_timeout` and `retry`, and the `after` gates run once it is reached. A soak catches a broken version only while the controller is alive enough to update the Application's status; a crash-looping controller leaves it `Healthy`, so only an external gate (Prometheus on the controller's metrics) catches that. Automatic rollback stays allowed unless the upgrade is flagged ([ADR 0015](0015-migration-aware-releases.md)): when Argo CD cannot sync, the rollback write only returns `deploy/argocd` to the last good content, and the failure surfaces as `deploy.failed` followed by a failed rollback. Repair is then manual: under a global freeze, `doorstep rollback argocd` (rollbacks are never frozen) writes the last good content to `deploy/argocd` where none was written, and when Argo CD cannot apply it the previous pin is rendered and applied directly. A revert on `main` is not used, since the freeze holds its promotion. Staging cannot cover Argo CD, which is cluster-scoped.
- An image the GitOps repository builds deploys with the merge that changes its build inputs, gated like any promotion; no second pull request copies its digest. The guarantee that the pinned image is the one CI built from `main` rests on the registry accepting pushes of those tags only from that CI.
- The escape hatch when doorstep is down is a forward commit to `deploy/<app>` restoring an earlier tree, or switching the Application back to `main`. A commit to the branch lasts only until doorstep's next promotion unless the same change lands on `main`.
- Acceptance rests on real promotions and the failures they met. A path no real promotion has exercised is proven only by its hermetic tests and the fakes behind them, until one does.
