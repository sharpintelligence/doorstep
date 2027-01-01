# Promoted apps

A promoted app is software that exists only in your GitOps repository: a Helm chart bumped by Renovate, digests in chart values, `image:tag@sha256:...` in raw manifests, or an image the repository builds itself. doorstep deploys the repository's own content, pinning the images it builds on the way ([below](#images-the-repository-builds)). Merging to `main` is the approval, by a person or by an [approver you configure](#merge-through-an-approver), and doorstep decides when that merge reaches the cluster, through the app's queue, gates, retries and locks. The settings and their rules are in [configuration.md](configuration.md#promoted-apps); the design is [ADR 0025](decisions/0025-promoted-apps-deploy-through-forward-only-branches.md).

## How it works

Each promoted app has its own branch, `deploy/<app>`, in the GitOps repository, and its Argo CD Application tracks that branch instead of `main` (software outside the cluster can be [synced by a check run](#apps-synced-by-a-check-run) instead). When a merge to `main` changes the app's content, doorstep queues it, runs the gates, then adds a commit to `deploy/<app>` carrying that merge's files and waits for Argo CD to sync exactly that commit. Argo CD still applies everything; doorstep never syncs or touches the cluster. Apps doorstep does not manage keep tracking `main`.

## Examples

A raw-manifest app such as ntfy:

```yaml
apps:
  - name: ntfy
    source:
      repo: example-user/homelab
      required_checks: [lint]
    promote:
      paths: [kubernetes/apps/ntfy, kubernetes/app-baseline]
```

A chart such as kube-prometheus-stack. Its Application cannot read the chart from a Helm repository, so keep a chart in the repository and point the Application at that path (every source on `deploy/kube-prometheus-stack`). It can be the vendored chart, or a wrapper chart whose `Chart.yaml` and `Chart.lock` name the upstream chart as a dependency, which Argo CD fetches when it renders:

```yaml
apps:
  - name: kube-prometheus-stack
    source:
      repo: example-user/homelab
      required_checks: [lint]
    promote:
      paths:
        - kubernetes/monitoring/kube-prometheus-stack
        - kubernetes/monitoring/alerting
    argocd:
      application: kube-prometheus-stack
      sync_timeout: 20m
    gates:
      after:
        - type: health
        - type: soak
          duration: 10m
```

Traefik and other cluster-scoped components are configured the same way.

## Switch an Application to its branch

1. Make sure the Application exists, then add the app to the configuration. doorstep creates `deploy/<app>` at the `main` commit the Application last synced, or at the head of `main` when the Application has no usable synced revision, so check the Application is synced first.
2. Change the Application so that every source has `targetRevision: deploy/<app>`, including shared and `ref:` sources, and merge that to `main`.
3. Argo CD syncs the Application on the branch and finds the same content, so nothing changes in the cluster.

While the Application still tracks `main`, doorstep queues nothing for the app and only keeps the branch level with what the Application syncs, so the switch does not undo a merge that landed in between. None of that is a deployment, and the app has no rollback target until its first promotion. If `deploy/<app>` already exists, doorstep adopts it. To stop managing an app, remove it from the configuration, point the Application back at `main` and delete the branch.

### A brand-new app

An app whose Application doesn't exist yet can take either path:

- **Sync on `main` first, then switch.** Merge the Application tracking `main`, let Argo CD sync it, then follow the steps above in a later merge. The first version is deployed by Argo CD from `main`, without doorstep's gates, and the branch starts at the commit it synced. When the Application switches, doorstep compares the head of `main` with what the branch carries: a merge under `promote.paths` that landed after the synced commit is queued and promoted through the gates. Switch once Argo CD has synced the head of `main` if nothing should promote then.
- **Start on the branch.** Add the Application, with every source on `targetRevision: deploy/<app>`, and the app's configuration entry in the same merge. The Application shows `Unknown` until the branch exists. On its next onboarding pass once the Application exists, doorstep finds no synced revision and creates `deploy/<app>` at the head of `main`, which already holds the app, and Argo CD syncs it from there. While the Application doesn't exist yet, each pass logs the error and the next one tries again.

Either way the first version is installed ungated: there is no earlier version to gate it against or roll back to, and doorstep queues nothing for content that `deploy/<app>` already runs. Every later change under `promote.paths`, including one that landed on `main` after the commit the branch starts at, is queued and gated. Starting on the branch saves a merge and never leaves the app on `main`; check the first install by hand (the Application `Synced` and `Healthy`, and whatever the gates would have checked). Prefer syncing on `main` first when the app needs a running version before its gates mean anything, for example a gate that queries metrics the app itself produces only once it runs.

An Application source doorstep cannot promote (a chart from a Helm repository, an OCI registry or another git repository, or a source with neither `path` nor `ref`) is not rejected when you add the app. The first promotion fails as a `configuration` failure before anything is written, with a reason naming the source; fix the Application and request a deploy.

## What promotes

A push is queued for the app when a file under `promote.paths` differs from what `deploy/<app>` runs, ignoring files that match the [ignore patterns](configuration.md#commits-that-change-nothing-deployable) (the built-ins and `source.ignore_paths`). Pushes that touch nothing the app runs create no deployment. A queued promotion whose change turns out to be empty by the time it runs, for example a revert merged while it waited, ends `skipped`. Manual and urgent deploys are never skipped.

The queue works as for any app: a green merge waits for its `required_checks`, a newer merge supersedes an older one still waiting and carries its changes, and freezes, gates, retries, staging and `argocd.sync_timeout` apply. Blocked versions are not promoted automatically. The promotion carries the whole repository tree from the merge, so content the app reads from an unlisted path is promoted with it, but a change to that path alone does not start a promotion until the path is listed. The Application manifest is on the branch too, but Argo CD applies it from `main`.

## Images the repository builds

An app whose image the GitOps repository builds itself, say from `images/worker`, lists it under [`promote.images`](configuration.md#images-built-in-the-gitops-repository). The image's build inputs then count as the app's content: a merge that changes them is promoted like a manifest change, and the promotion waits for the image's tag, writes `deploy/<app>` with the digest pinned, and writes the same pin to `main`. One merge and no re-pin pull request. Merges that only change manifests keep the digest the app runs.

## Staging

With `staging.enabled`, a promotion stages first: `resolving → staging → pinning`. doorstep commits a parameter file naming the merged `main` commit and the app's `promote.paths` to the branch `doorstep-staging-promoted` of the GitOps repository, and your ApplicationSet renders the staging overlay at that commit into a temporary namespace. Only when the staging gates pass does doorstep write the promotion commit to `deploy/<app>`; a failure in staging leaves `deploy/<app>` where it was. Rollbacks never stage.

```yaml
apps:
  - name: ntfy
    source:
      repo: example-user/homelab
      required_checks: [lint]
    promote:
      paths: [kubernetes/apps/ntfy, kubernetes/app-baseline]
    staging:
      enabled: true
      path: kubernetes/staging/ntfy
```

The staging overlay composes the app's paths with relative references, such as `../../apps/ntfy`, and adds the [safety profile](staging.md#safety-profile). Promoted files carry no image, so they need an ApplicationSet of their own; the template is in [staging.md](staging.md#promoted-apps). Staging cannot cover cluster-scoped components: a second CRD, operator or controller in the same cluster would fight the first, and the staging AppProject refuses cluster-scoped resources other than `Namespace`. Keep staging off for those apps.

## Promote in order

Some apps must take a merge one after the other. A controller that refuses resources of another minor version has to run the new version before the resources it manages are promoted. `promote.after` names the apps whose promotion of the same merge must succeed first:

```yaml
apps:
  - name: controller
    source:
      repo: example-user/homelab
      required_checks: [lint]
    promote:
      paths: [kubernetes/apps/controller]
  - name: workers
    source:
      repo: example-user/homelab
      required_checks: [lint]
    promote:
      paths: [kubernetes/apps/workers]
      after: [controller]
```

A merge that changes both is queued for both as usual. The `workers` deployment of that commit then waits in the queue, before its before gates and staging, until the `controller` deployment of the same commit has ended:

| The `controller` deployment | The `workers` deployment |
| --- | --- |
| succeeded, or `skipped` because the controller already runs that content | goes ahead |
| failed, whether or not it was then rolled back, or was cancelled | ends `failed` without writing to `deploy/workers`, with a reason such as `controller deployment #12 of 0123456789ab failed, so this promotion did not start (promote.after)`, class `configuration`, and is never rolled back |
| none: the merge changes nothing the controller runs | goes ahead at once |

After a failure, fix and promote the controller, then `doorstep deploy workers <sha>`, or merge a fix that changes both apps so they promote in order again.

- **Superseded.** If a newer merge supersedes the controller's deployment, `workers` waits for the deployment that replaced it, which carries the same change.
- **Earlier merges.** A merge's deployment of `workers` also waits while a promotion of the controller from an earlier merge is queued or running, or not yet queued (for up to `promote.after_timeout`), since the newer `workers` commit carries every earlier change. Only the controller's promotion of the same merge decides whether `workers` goes ahead.
- **Not queued yet.** While the controller's promotion of the merge is not queued, because its required checks are still running or failing or a block holds it, `workers` waits at most `promote.after_timeout` (default `1h`) from when it was queued, then fails the same way. Once the controller's deployment is queued, `workers` waits for it however long that takes, including while a freeze or a `schedule` gate holds it.
- **What waits.** Only the dependent's own queue waits: other apps, and the controller, go on. Rollbacks never wait, and a freeze of `workers` holds it as usual. With [staging](#staging), `workers` stages only after the controller's promotion to production has succeeded.
- **Manual and urgent deploys.** A merge's deployment waits even when it is made urgent. A deploy requested with `doorstep deploy`, urgent or not, waits only for a promotion of that same commit by a named app that is queued, running, or ended after the request; an outcome from before the request does not count, so an older commit can be redeployed whatever the named app did with it then.
- **Watching it.** While it waits, the app page, the deployment page, `doorstep queue workers` and `GET /api/v1/apps/workers/queue` show `waiting for controller deployment #12 to finish first (promote.after)`, reason `promote_after` ([api.md](api.md#queue-entries)). Its GitHub deployment stays `queued` and ends `failure` with the reason if it does not start.
- **Restarts.** The wait is worked out from the deployments in Postgres every time the queue is read, so a restart or another replica carries on where it was.

The named apps must be promoted apps with the same `source.repo` and `source.branch`. An unknown or non-promoted app, the app itself, more than 10 names, or apps that wait for each other in a cycle are refused when the configuration loads. The design is in [ADR 0025](decisions/0025-promoted-apps-deploy-through-forward-only-branches.md#promotion-order-across-apps).

## Watch a promotion

- The app page, `doorstep deployments <app>` and `doorstep queue <app>` show promotions like any app's deploys; the deployment page shows gates and sync attempts, and links the pull request merged into `main` that made the deployment's commit. Gate results are posted as commit statuses on the merged `main` commit, so the Renovate pull request shows how its promotion went.
- The app page shows the pending change: the files under `promote.paths` that differ between the `main` commit `deploy/<app>` carries and the head of `main`, ignored files left out. The page of the deployment in flight or the one running shows it too. `GET /api/v1/apps/<app>/pending` returns the same ([api.md](api.md#promoted-apps)). It is read from GitHub at most every 30 seconds and lists up to 100 files, saying so when the change is larger. If GitHub cannot be read, the last answer is shown; if there is none yet the page says so and the rest of the page still works. If someone else's commit is the head of `deploy/<app>` and it is not on `main`, the pending change is not known.
- `git log deploy/<app>` has one commit per deployment, naming the `main` commit it carries.
- [Notifications](notifications.md), GitHub deployments and the [log lines](operating.md#following-a-deploy-in-the-logs) work as for any app.

## Pull requests and blocks

After a rollback the rolled-back change is still on `main`, and a merge that leaves the blocked files as they are is not promoted ([operating.md](operating.md#promoted-apps)). So that this shows before the merge, doorstep posts a `doorstep/<app>/blocked` commit status on the head of every open pull request into `main` that changes a file under the app's `promote.paths` (ignored files do not count):

- `failure` when a block of the app would hold what `main` holds after merging the pull request (the head of `main` with the pull request's changed files), naming the block and the blocked merge, so a values change beside a rolled-back chart bump shows that merging it will not deploy;
- `success` otherwise, including once the pull request changes a blocked file or the block is cleared.

The status links to the app's page when `server.public_url` is set. doorstep lists open pull requests on every poll (`intake.poll_interval`, or every minute with polling off), up to the 100 most recently updated per repository, and reads each new head once, at most 10 new heads per app per poll; a merge to `main` or a block created or cleared shows on the next poll. A head that cannot be read, such as a fork's, is retried after 15 minutes. It needs no extra webhook events, uses the *Pull requests* and *Commit statuses* permissions the App already has, and is off with `source.statuses: false`. Like doorstep's other `doorstep/` statuses it never counts as CI. Do not make it a required check: pull requests that leave the app's paths alone never get it.

If someone else writes to `deploy/<app>`, automatic promotions stop and fail with a reason naming that commit until an operator requests a deploy, which builds on top of it. The next promotion carries a `main` tree again, so a hotfix pushed to the branch lasts only until then unless it is also on `main`.

## Manual deploys

`doorstep deploy <app> <sha>` queues a commit of `main`, for example to promote a change that was ignored or to redeploy one. `--urgent` runs it next. The app is promoted to that commit's content. See [operating.md](operating.md#deploys).

## Renovate

The merge of a Renovate pull request is the approval, so keep automerge off, merge each one yourself or [through an approver](#merge-through-an-approver), and let new releases age first:

```json
{
  "minimumReleaseAge": "7 days",
  "automerge": false,
  "packageRules": [
    {
      "matchPackageNames": ["/prometheus/", "/grafana/"],
      "groupName": "monitoring"
    }
  ]
}
```

Group updates that must move together, so one merge is one promotion. doorstep edits no files, so it works with whatever format Renovate writes.

## Merge through an approver

An external reviewer, such as a service that reviews dependency updates, can approve pull requests into `source.branch` without access to the repository: it asks doorstep to merge, and doorstep checks the pull request itself before it does. This is off until you configure it:

```yaml
delegated_merge:
  approvers: ["token:update-reviewer"]
  authors: ["id:29139614"]
  never_merge_paths: [kubernetes/apps/ntfy/secrets/**]
```

1. Find the numeric ID of the account that opens the pull requests, for example with `gh api 'users/renovate[bot]' --jq .id`. List only accounts that nobody else can act as; `github-actions[bot]` is any workflow in the repository.
2. Create the approver's token with the role `viewer`: `doorstep token create --name update-reviewer --role viewer`. With a higher role it is refused.
3. Give every app it may merge for a `source.required_checks`, and a `migrations` block if the approver will flag migrations.
4. Give at least one of the repository's promoted apps a [notification target](notifications.md) that receives `merge.misplaced`.
5. If doorstep's own configuration is in this repository under a path that does not contain `doorstep`, add it to `never_merge_paths`.

To let it merge in other repositories too, or files of this one that no promoted app covers, list them under [`delegated_merge.repositories`](configuration.md#delegated_mergerepositories). The same checks apply there, with three differences:

- The subject of the merge commit names the repository, such as `Update shop (#42)`.
- A change flagged as a migration is merged only if an app that doorstep deploys from that branch reads the trailer, which for an image app means a `migrations` block. Otherwise a person has to merge it.
- After the merge, an image app's source repository goes through that app's queue and gates as after any merge. Files that no app covers have neither.

The approver then calls the [API](api.md#delegated-merge) with the pull request, the exact head commit it reviewed, the exact commit of `source.branch` it reviewed against, its reason, its policy version and a link to its evidence. doorstep merges only when:

- the pull request is open, not a draft, from the same repository, into `source.branch`, and still at that commit;
- `source.branch` is still at the commit the approver named. Every merge moves it, so approvals of other open pull requests have to be renewed against the new commit;
- a listed author opened it, made and signed every commit, and nobody else has pushed to its branch;
- every file it changes is under some promoted app's `promote.paths`, outside `.github`, outside paths that name doorstep and outside `never_merge_paths`, or is allowed by an entry in `repositories`;
- the `required_checks` of every app and entry it changes are green on that commit.

Anything else is refused and left for a person to merge. A branch you pushed a fix to is one example; merge it yourself. The merge commit carries who approved, why, the policy version and the evidence link as `Doorstep-Approv*` trailers under a subject doorstep writes, such as `Update ntfy (#42)`, and the audit log has every request, refusals included.

The approver can do nothing else: it cannot deploy, roll back, freeze or report a gate, and the merge goes through the app's queue, gates and freezes like any other. `doorstep token revoke update-reviewer` stops it at once; removing it from the configuration works from the next restart.

### A base branch that moves during the merge

GitHub refuses a merge if the head changed, but has no way to name the commit it should go onto. doorstep reads `source.branch` together with the pull request as the last thing before the merge, and compares the merge commit's parent afterwards. A push in the moment between, usually well under a second, ends up in the merge without a review. doorstep then answers `merged_onto_moved_base`, whichever request made the merge, records it and logs a warning. The change is on the right branch and goes through the app's queue and gates, so there is nothing to undo at once. Look at the commits between the two that the answer names. If the approver never got that answer, because doorstep or GitHub failed right after the merge, doorstep sends `merge.misplaced` with both commits when it finds out.

Branch protection can close this gap: with "Require branches to be up to date before merging", GitHub itself refuses a pull request that does not contain the newest commit of the branch. Three things to know:

- The setting is part of GitHub's required status checks and does nothing until at least one check is required there. `source.required_checks` in doorstep does not count.
- It works only if doorstep's App cannot bypass the rule.
- Every merge makes all other open pull requests out of date. Such a pull request passes doorstep's checks, and then GitHub refuses it. doorstep cannot tell that from a passing problem and answers `503` every time, until the branch is updated. Let the update bot keep its branches up to date.

A merge queue does not close it, because it merges onto whatever is newest when its turn comes.

### A merge into the wrong branch

GitHub cannot tie a merge to a base branch. If someone changes the pull request's base in the moment between doorstep's last check and the merge, the change lands on that other branch. doorstep then answers `merged_into_wrong_base`, records it in the audit log and sends `merge.misplaced`, naming the commit and the branch, once. If GitHub cannot be read right after the merge, doorstep keeps checking every minute, also after a restart, and alerts as soon as it knows. After 15 minutes without an answer it sends `merge.misplaced` saying that the merge could not be confirmed: look at the pull request to see whether it was merged, and into which branch.

Act on a misplaced merge at once:

1. If the branch is `deploy/<app>`, Argo CD is already running the commit, without gates. Run `doorstep deploy <app> <sha>` with the `main` commit that should run; it builds on top of the misplaced one. Automatic promotions of the app stay stopped until you do. `--urgent` puts it ahead of the queue.
2. On any other branch, revert the commit.
3. Find who changed the base in the pull request's timeline.
4. Open a new pull request for the change; `main` does not have it.

The design is [ADR 0029](decisions/0029-an-allowlisted-approver-can-merge-into-a-promoted-app-s-source-branch.md).

## Upgrades that cannot be rolled back safely

Some upgrades change things a rollback does not undo: new or changed CRDs, or state that an operator or Argo CD migrates on start. Flag them with a `migrations` block, as for an app with a database: a flagged promotion runs a `when: migration` [backup gate](gates.md#backup), rolling back across it needs `--confirm-migration-rollback`, and it is never rolled back automatically ([operating.md](operating.md#releases-that-cannot-be-rolled-back-safely)).

The repository is shared, so only the app's own changes count. `migrations.paths` match changed files under the app's `promote.paths`, written from the repository root; a pattern naming a directory without a glob, such as `compose/datastore`, covers every file below it. A `Doorstep-Migration: true` trailer or a label in `migrations.labels` counts only when its commit changes a file under `promote.paths` other than ignored files, and only commits that changed the app since its last deploy are read, however busy the rest of the repository is. A commit that changes several apps flags each of them.

A pattern such as `**/crds/**` only matches CRDs committed to the repository. With a wrapper chart, only `Chart.yaml` and `Chart.lock` change and the upstream chart is fetched when Argo CD renders, so no committed file shows a CRD change. Use one of:

- a label on the pull request, added by the reviewer or by Renovate for major updates;
- the trailer in the squash message, which an [approver](#merge-through-an-approver) asks for with `"migration": true`;
- `paths: [<app path>/Chart.lock]` for a CRD-heavy app, which flags every chart update of it.

```yaml
apps:
  - name: cert-manager
    source:
      repo: example-user/homelab
      required_checks: [lint]
    promote:
      paths: [kubernetes/apps/cert-manager]
    migrations:
      labels: [not-reversible]
      paths: [kubernetes/apps/cert-manager/Chart.lock]
```

```json
{
  "packageRules": [
    {
      "matchUpdateTypes": ["major"],
      "addLabels": ["not-reversible"]
    }
  ]
}
```

Labels need the App's *Pull requests: read* permission on the repository.

## Apps synced by a check run

Software that does not run in the cluster, such as a Docker Compose stack on a host outside it, has no Argo CD Application. Such an app can still be a promoted app: the GitOps repository's own CI applies each push to `deploy/<app>`, and doorstep waits for that workflow's apply check run instead of an Argo CD sync. doorstep never runs anything on the host and holds no credential for it; it writes the same promotion commits as for any promoted app. The design is [ADR 0028](decisions/0028-promoted-compose-stacks-converge-from-their-deploy-branch.md).

```yaml
apps:
  - name: datastore
    source:
      repo: example-user/homelab
      required_checks: [lint]
    promote:
      paths: [compose/datastore]
      sync:
        check: converge / apply
        timeout: 20m
    migrations:
      paths: ["compose/datastore/**"]
    gates:
      before:
        - type: checks
        - type: schedule
          timezone: UTC
          windows:
            - {effect: allow, name: maintenance, cron: "0 2 * * 6", duration: 3h}
      after:
        - type: prometheus
          name: datastore-up
          query: min(probe_success{job="datastore"})
          condition: "== 1"
          no_data: fail
          initial_delay: 2m
          success_threshold: 3
```

### What the GitOps repository runs

A workflow on every `deploy/<app>` push applies the commit. Keep the file on the branch a thin trigger that calls a reusable workflow on `main`, because promotions carry `.github/workflows` forward unchanged from the branch's earlier head. The reusable workflow should:

- apply nothing unless the pushed commit is still the head of `deploy/<app>`, carries a `Doorstep-App-Commit` trailer (the onboarding commit has none), has the tree of that `main` commit outside `.github/workflows`, and the files under the app's paths were last changed on `main` by a merged pull request that doorstep did not author;
- run the apply in one job whose check run is the name in `promote.sync.check`. GitHub names a called job's check run `<caller job> / <called job>`, and that full name is what doorstep matches;
- fail that job only when the apply itself fails, and cancel the run when it applies nothing (the head moved, a lock wait ran out, the host could not be reached), so a fault a rollback would hit too never starts one;
- end before `promote.sync.timeout`, and run only on runners that do not also run pull request jobs.

Add the trigger file to `main` before the app's configuration: `deploy/<app>` starts with the workflow files of the commit it is created at.

### How a promotion is judged

doorstep reads the check runs on exactly the promotion commit, through the *Checks* permission it already uses for `required_checks`. It counts only runs created by GitHub Actions, named exactly `promote.sync.check`, and started no earlier than a minute before the deployment moved to `pinning`. The newest of them decides:

| Newest run | Result |
| --- | --- |
| `success` | Synced; the after gates run. |
| `failure` or `timed_out` | The deploy fails as `check_run_failed`, class `version`. It is eligible for `auto_rollback` unless it is a [flagged upgrade](#upgrades-that-cannot-be-rolled-back-safely). |
| `cancelled`, `skipped`, `neutral`, `stale` or `action_required`, or still running | Not a result: doorstep keeps waiting for a newer run. |
| none completed by `promote.sync.timeout` | The deploy fails as `no_check_run`, class `transient`, and is never rolled back: a trigger that did not fire, a misspelt check name or a CI outage does not turn into a rollback that would need CI too. |

A sync by a check run is never retried. Re-running the apply job from GitHub before the deadline makes a newer run on the same commit, which counts. A rollback always writes a new commit, even when the earlier tree equals what the branch holds, so it gets a fresh apply and a fresh check run. doorstep polls the check runs every few seconds at first and every 15 seconds after that. If doorstep itself is down while the apply runs, for example because the stack being promoted holds doorstep's database, the deployment resumes in `syncing` and reads the check runs once before applying the deadline, so a run that finished during the outage still decides.

### Onboarding and gates

There is no tracking window. When the app is configured and `deploy/<app>` does not exist, doorstep creates it at the head of `main`, and from then on queues every merge that changes the app's paths, including one that the converge from `main` already applied. The first version is installed ungated. To stop managing the app, remove it from the configuration and hand it back to the converge from `main`.

What runs is visible to doorstep only through the check run and through metrics, so there is no default after gate, and `argocd`, `retry`, `staging` and the `health`, `soak` and `job` gates are refused. Pod diagnostics never read such an app. Watch a stack after it starts with a `prometheus` after gate, using `initial_delay` and `success_threshold` with probes of its endpoints or its own metrics, or with an `external` gate. `backup`, `lock`, `schedule` and `external` work as before gates. `doorstep argocd status` refuses the app.

## Limits

- Staging is opt-in. A promoted app with `staging.enabled` runs the merged `main` commit in a temporary namespace before the promotion commit is written ([staging.md](staging.md#promoted-apps)). Leave it off for cluster-scoped components such as CRDs, operators, Argo CD and Traefik, which cannot run a second copy in the same cluster.
- Every source of the Application must track `deploy/<app>`, and a promoted app cannot share its Application with another app ([configuration.md](configuration.md#promoted-apps)).
- Application sources that read a Helm repository, an OCI registry or another git repository are not supported; keep the chart in the repository, vendored or as a wrapper chart whose dependencies Argo CD fetches.
- Rollback writes a forward commit with the target's tree, `auto_rollback` applies as for image apps except across a [flagged upgrade](#upgrades-that-cannot-be-rolled-back-safely), and a rollback blocks the rolled-back change (files, not a commit) until a merge changes one of them. `doorstep block` works against what `deploy/<app>` carries. Details are in [operating.md](operating.md#promoted-apps) and [ADR 0026](decisions/0026-promoted-app-versions-and-blocks.md).
- Only add the app once every replica runs a release that supports promoted apps; the branch cannot be protected, see the [security posture](architecture.md#security-posture).
