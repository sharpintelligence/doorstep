# Promoted apps

A promoted app is software that exists only in your GitOps repository: a Helm chart bumped by Renovate, digests in chart values, or `image:tag@sha256:...` in raw manifests. There is no image for doorstep to pin, so it deploys the repository's own content. Merging to `main` is the approval, and doorstep decides when that merge reaches the cluster, through the app's queue, gates, retries and locks. The settings and their rules are in [configuration.md](configuration.md#promoted-apps); the design is [ADR 0025](decisions/0025-promoted-apps-deploy-through-forward-only-branches.md).

## How it works

Each promoted app has its own branch, `deploy/<app>`, in the GitOps repository, and its Argo CD Application tracks that branch instead of `main`. When a merge to `main` changes the app's content, doorstep queues it, runs the gates, then adds a commit to `deploy/<app>` carrying that merge's files and waits for Argo CD to sync exactly that commit. Argo CD still applies everything; doorstep never syncs or touches the cluster. Apps doorstep does not manage keep tracking `main`.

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

A chart such as kube-prometheus-stack. Its Application cannot read the chart from a Helm repository, so vendor the chart into the repository and point the Application at that path (every source on `deploy/kube-prometheus-stack`):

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

An Application source doorstep cannot promote (a chart from a Helm repository, an OCI registry or another git repository, or a source with neither `path` nor `ref`) is not rejected when you add the app. The first promotion fails as a `configuration` failure before anything is written, with a reason naming the source; fix the Application and request a deploy.

## What promotes

A push is queued for the app when a file under `promote.paths` differs from what `deploy/<app>` runs, ignoring files that match the [ignore patterns](configuration.md#commits-that-change-nothing-deployable) (the built-ins and `source.ignore_paths`). Pushes that touch nothing the app runs create no deployment. A queued promotion whose change turns out to be empty by the time it runs, for example a revert merged while it waited, ends `skipped`. Manual and urgent deploys are never skipped.

The queue works as for any app: a green merge waits for its `required_checks`, a newer merge supersedes an older one still waiting and carries its changes, and freezes, gates, retries and `argocd.sync_timeout` apply. Blocked versions are not promoted automatically. The promotion carries the whole repository tree from the merge, so content the app reads from an unlisted path is promoted with it, but a change to that path alone does not start a promotion until the path is listed. The Application manifest is on the branch too, but Argo CD applies it from `main`.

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

The owner's merge of a Renovate pull request is the approval, so keep automerge off and let new releases age first:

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

## Limits

- Staging is not available for promoted apps yet.
- Every source of the Application must track `deploy/<app>`, and a promoted app cannot share its Application with another app ([configuration.md](configuration.md#promoted-apps)).
- Helm repository, OCI and external git sources are not supported; vendor the chart into the repository.
- Rollback writes a forward commit with the target's tree, `auto_rollback` applies as for image apps, and a rollback blocks the rolled-back change (files, not a commit) until a merge changes one of them. `doorstep block` works against what `deploy/<app>` carries. Details are in [operating.md](operating.md#promoted-apps) and [ADR 0026](decisions/0026-promoted-app-versions-and-blocks.md).
- Only add the app once every replica runs a release that supports promoted apps; the branch cannot be protected, see the [security posture](architecture.md#security-posture).
