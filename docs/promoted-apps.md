# Promoted apps

A promoted app is software that exists only in your GitOps repository: a Helm chart bumped by Renovate, digests in chart values, or `image:tag@sha256:...` in raw manifests. There is no image for doorstep to pin, so it deploys the repository's own content. Merging to `main` is the approval, and doorstep decides when that merge reaches the cluster, through the app's queue, gates, retries and locks.

Examples that fit: ntfy as raw manifests, Grafana or another namespaced app with a database, kube-prometheus-stack, Traefik, cert-manager. Settings are in [configuration.md](configuration.md#promoted-apps); the design is [ADR 0025](decisions/0025-promoted-apps-deploy-through-forward-only-branches.md).

## How it works

Each promoted app has its own branch, `deploy/<app>`, in the GitOps repository. The app's Argo CD Application tracks that branch instead of `main`. When a merge to `main` changes the app's content, doorstep queues it, runs the gates, then adds a commit to `deploy/<app>` carrying that merge's files and waits for Argo CD to sync exactly that commit. Argo CD still applies everything; doorstep never syncs or touches the cluster.

Everything else about the repository stays as it is: the Application manifests live on `main` and are applied by whatever applies them today, and apps doorstep does not manage keep tracking `main`.

## Configure the app

```yaml
apps:
  - name: ntfy
    source:
      repo: example-user/homelab
      required_checks: [lint]
    promote:
      paths: [kubernetes/apps/ntfy, kubernetes/app-baseline]
    argocd:
      application: ntfy
```

- `source.repo` is the GitOps repository and `source.branch` (default `main`) the branch whose merges approve changes.
- `promote.paths` lists every directory or file the Application reads, across all its sources, including shared ones such as a baseline and files referenced from `helm.valueFiles`. Paths may be shared with other promoted apps; each promotes on its own.
- `required_checks` names the GitOps repository's own CI.
- Not allowed with `promote.paths`: `image`, `gitops`, `pin`, `deploy.mode`, `migrations` and `staging`. `auto_rollback` has no effect.
- The GitHub App needs nothing beyond the [usual permissions](install.md#2-github-app).

Add the app only after every doorstep replica runs a release that supports promoted apps.

## Switch an Application to its branch

1. Add the app to the configuration. doorstep creates `deploy/<app>` at the commit of `main` the Application last synced, so the branch starts with exactly what runs.
2. Change the Application so that every source has `targetRevision: deploy/<app>`, including shared sources and `ref:` sources, and merge that to `main`.
3. Argo CD syncs the Application on the branch and finds the same content, so nothing changes in the cluster.

Every source must be a path in the GitOps repository covered by `promote.paths`. An Application that reads a chart from a Helm repository, an OCI registry or another git repository is refused: its version lives in the Application manifest on `main`, where a bump would bypass doorstep.

While the Application still tracks `main`, doorstep queues nothing for the app. It only keeps `deploy/<app>` level with whatever the Application syncs, by adding `track(<app>)` commits, so the switch never undoes a merge that landed in between. These commits are not deployments. The newest one is the baseline that later merges are compared with.

If `deploy/<app>` already exists, doorstep adopts it as it is. To stop managing an app, remove it from the configuration, point the Application back at `main` and delete the branch in the GitOps repository.

## What promotes

Merging to `main` is the trigger. A merge is queued for the app when a file under `promote.paths` differs from what `deploy/<app>` runs, ignoring files that match the ignore patterns. Merges elsewhere in the repository, and changes that only touch ignored files, create no deployment for the app, not even a skipped one; they ship with the next change that does promote.

The queue works as for any app: a green merge waits for its `required_checks`, a newer merge supersedes an older one still waiting and carries its changes, and freezes, `before` and `after` gates, retries and `argocd.sync_timeout` apply. A promotion commit carries the whole repository tree from the merge, not only the app's paths, so content the app reads from an unlisted path such as a kustomize base under `../` is promoted too, but a change to it alone does not start a promotion until its path is listed. The Application manifest itself stays on `main` and is not promoted.

### Ignore paths

The [built-in patterns](configuration.md#commits-that-change-nothing-deployable) (Markdown, `docs/**`, `CODEOWNERS` and so on) and `source.ignore_paths` apply to the files under `promote.paths`. Add patterns for files that do not change what runs, such as a README beside the manifests. Set `source.default_ignore_paths: false` if a chart ships Markdown that Argo CD renders.

## Watch a promotion

- The app page (`/apps/<app>`), `doorstep deployments <app>` and `doorstep queue <app>` show queued, running and finished promotions like any app; the deployment page shows the gates and sync attempts. Gate results appear as commit statuses on the merged `main` commit, so the Renovate pull request shows how its promotion went.
- `git log deploy/<app>` is the history of what the cluster ran: one `promote(<app>)` commit per deployment, naming the `main` commit it carries, with `Doorstep-Deployment` and `Doorstep-App-Commit` trailers. Compare it with `main` to see a pending change.
- [Notifications](notifications.md) and GitHub deployments (environment = app name, on the GitOps repository) work as for any app.
- [Following a deploy in the logs](operating.md#following-a-deploy-in-the-logs) applies unchanged.

A promotion is reached when Argo CD reports exactly the promotion commit as synced. If someone else writes to `deploy/<app>`, automatic promotions stop and fail with a reason naming that commit until an operator requests a deploy, which builds on top of it. The next promotion carries a `main` tree again, so a hotfix pushed to the branch lasts only until then unless it is also on `main`.

## Manual deploys

`doorstep deploy <app> <sha>` queues a commit of `main` for the app, for example to promote a merge that was skipped or to redeploy one. `--urgent` runs it next. The app is promoted to that commit's content, so choose a commit whose checks you trust. See [operating.md](operating.md#deploys).

## Renovate

doorstep expects the owner to merge each Renovate pull request after reviewing it; the merge is the approval and the soak before it is Renovate's. Typical settings: `minimumReleaseAge` so new releases age before a pull request is proposed, grouping for charts and images that must move together, and `automerge` off. doorstep reads whatever format Renovate writes, because it edits no files.

## Limits

- **No staging.** `staging.enabled` is refused for promoted apps, which suits cluster-scoped components (Argo CD, CRDs, Traefik, operators) that cannot run twice in one cluster.
- **Every source tracks `deploy/<app>`.** Sources on `main` or at a fixed revision fail the deployment, and a promoted app cannot share its Argo CD Application with another app.
- **No Helm repository, OCI or external git sources.**
- **Rollback and blocks.** As documented in [configuration.md](configuration.md#promoted-apps): promoted apps cannot be rolled back through doorstep yet, and `auto_rollback` has no effect. Revert the merge on `main` and let it promote.
- **The branch cannot be protected** on a GitHub plan without rulesets. Treat the GitOps repository's admins and installed Apps as the writers of `deploy/<app>` ([security posture](architecture.md#security-posture)).
