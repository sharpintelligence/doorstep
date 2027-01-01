# Architecture

doorstep sits between GitHub and Argo CD. It decides *when* a merged commit is deployed and writes what should run into your GitOps repository: the image digest, or for [promoted apps](promoted-apps.md) a promotion commit on the app's `deploy/<app>` branch. Argo CD still applies every manifest, and for a promoted app [synced by a check run](promoted-apps.md#apps-synced-by-a-check-run), such as a Compose stack outside the cluster, the GitOps repository's own CI applies it.

```mermaid
flowchart LR
    subgraph github["GitHub"]
        app["App repo<br/>(code + CI)"]
        gitops["GitOps repo<br/>(manifests)"]
    end
    registry[("Container registry")]
    subgraph cluster["Kubernetes"]
        doorstep["doorstep"]
        pg[("Postgres")]
        argocd["Argo CD"]
        workloads["Your apps"]
    end
    prom["Prometheus"]
    notify["Slack / webhooks"]

    app -- "push, checks<br/>(webhook or poll)" --> doorstep
    ci["CI"] -- "image:&lt;commit sha&gt;" --> registry
    doorstep -- "resolve tag → digest" --> registry
    doorstep -- "commit the pin" --> gitops
    gitops --> argocd
    argocd -- "apply" --> workloads
    doorstep -. "read Application" .-> argocd
    doorstep -. "gate queries" .-> prom
    doorstep --- pg
    doorstep --> notify
    doorstep -- "commit statuses,<br/>deployments" --> app
```

## What it touches

| System | doorstep | How |
| --- | --- | --- |
| GitHub app repositories | reads pushes and CI results; writes commit statuses and GitHub deployments | one [GitHub App](install.md#2-github-app) |
| GitHub GitOps repository | writes the digest per deploy (and, with `gitops.pin_source_ref`, the `?ref=` of the app's remote manifests in the same file), as a commit or a pull request; for promoted apps, creates the `deploy/<app>` branch and writes promotion commits to it through the Git Data API, posts `doorstep/<app>/blocked` statuses on open pull requests, with [`delegated_merge`](configuration.md#delegated_merge) squash-merges a listed author's pull request for an approver (also in the other repositories listed there), and for an app synced by a check run reads the apply check run on each promotion commit; for apps with [staging](staging.md), creates the staging branch and commits and deletes one parameter file per run on it | the same App |
| Container registry | resolves `image:<full commit sha>` to a digest | anonymous or [registry credentials](configuration.md#registry-credentials) |
| Kubernetes | reads Argo CD `Application`s; optionally Jobs and pods, and starts backups for the [`backup` gate](gates.md#backup) | its ServiceAccount, read-only except the opt-in backup role |
| Postgres | queue, locks, history, gate results, tokens, sessions, audit log | `DOORSTEP_DATABASE_URL` |
| Prometheus | optional `prometheus` gates | [`prometheus[]`](configuration.md#prometheus) |
| Slack, webhooks | notifications | [`notifications[]`](configuration.md#notifications) |

Git is the only thing doorstep writes that changes what runs. It never syncs Argo CD, never applies manifests and holds no Argo CD token, so if doorstep is down, Argo CD keeps serving whatever is pinned. For an app synced by a check run, a push to `deploy/<app>` starts the GitOps repository's own CI apply; doorstep holds no credential for what that workflow applies to and starts no workflow any other way.

## A deploy

1. **Intake.** A push to the followed branch arrives by webhook or the poller. doorstep waits until the commit's required checks are green, then queues it. Commits that only change documentation end as `skipped` deployments without deploying ([details](configuration.md#commits-that-change-nothing-deployable)), here or when a queued one's turn comes.
2. **Queue.** One deploy per app at a time, and one per Argo CD Application when apps share one. A promoted app with `promote.after` waits for the named apps' promotions of the same merge. Several queued commits collapse into the newest; urgent deploys and rollbacks jump ahead.
3. **Before gates.** CI, freeze locks, deploy windows, backups, external approvals ([gates.md](gates.md)).
4. **Resolve.** `image.repository:<commit sha>` becomes a digest, for every image of an app with several. A blocked digest stops here. A promoted app has no image: the merged commit's files are read instead.
   For an app with staging, the candidate then runs in a temporary namespace that your ApplicationSet renders from a file doorstep commits, and must pass its staging gates before the pin ([staging.md](staging.md)).
5. **Pin.** The digest, or all digests of an app with several images, is written to the kustomization or YAML file in the GitOps repository in one commit, with trailers naming the app, deployment and previous digest. For a promoted app the pin is a commit on `deploy/<app>` carrying the merged commit's files.
6. **Sync.** doorstep waits until Argo CD has synced a revision containing the pin and the Application is healthy; for a promoted app, exactly the promotion commit. A deploy that is not healthy in time is retried on the same pin before it fails, to tell a bad node from a bad version; an attempt that stays degraded for a minute ends early. A promoted app synced by a check run waits instead for the GitOps repository's apply check run on the promotion commit, and is never retried.
7. **After gates.** Health, soak, Prometheus queries, validation Jobs, external tests.
8. **Done.** `succeeded`, or `failed` and, with `auto_rollback`, a rollback that re-pins the last good digest and blocks the bad one.

```mermaid
stateDiagram-v2
    [*] --> queued
    queued --> resolving
    resolving --> pinning
    resolving --> staging
    staging --> pinning
    pinning --> syncing
    syncing --> verifying
    verifying --> succeeded
    queued --> superseded
    resolving --> superseded
    queued --> skipped
    queued --> failed
    resolving --> failed
    staging --> failed
    pinning --> failed
    syncing --> failed
    verifying --> failed
    syncing --> syncing
    queued --> cancelled
    resolving --> cancelled
    staging --> cancelled
    pinning --> cancelled
    syncing --> cancelled
    verifying --> cancelled
```

Any unfinished deployment can be cancelled. A rollback is a new deployment of kind `rollback` that runs the same path with the target digest preset ([operating.md](operating.md#rolling-back)).

## Security posture

doorstep's GitHub App holds *Contents* write on the GitOps repository and needs no *Workflows*. With `delegated_merge`, an allowlisted API token can have doorstep merge a pull request into a promoted app's source branch or a listed repository; doorstep trusts nothing the caller says about it and checks head, author, pushes, signatures, paths and required checks at GitHub first ([ADR 0029](decisions/0029-an-allowlisted-approver-can-merge-into-a-promoted-app-s-source-branch.md)). For promoted apps, `deploy/<app>` branches cannot be protected on a GitHub plan without rulesets, so the repository's admins and installed Apps are the accepted writers of those branches, and Argo CD runs whatever they hold. For an app synced by a check run, the GitOps repository's workflows are part of that boundary: they must apply only the branch's head and only content that `main` holds by way of a merged pull request another author opened, which can carry doorstep's own earlier commits in its base ([ADR 0028](decisions/0028-promoted-compose-stacks-converge-from-their-deploy-branch.md)). doorstep's pushes use the App's installation token and trigger any `on: push` workflow that does not filter branches. Promotion commits carry `.github/workflows` forward unchanged, since GitHub refuses a push by an App without *Workflows* that changes workflow files ([ADR 0025](decisions/0025-promoted-apps-deploy-through-forward-only-branches.md)).

## Running more than one replica

Replicas coordinate only through Postgres: queue claims are leases, locks and blocks are rows, and every deployment resumes from its stored state after a restart or handover. A replica moves a deployment, records its gate results or writes its lineage only while it holds its lease, so one that lost its lease (a long pause, or a lost database connection) stops at its next such write and leaves the deployment to the replica that took over, logging `queue lease lost; stopping` at `warn`. One replica is the default and is enough for a homelab.

## doorstep deploying itself

doorstep can follow its own repository and pin its own image like any other app. A rolling update keeps the old version running until the new one is ready, and reverting the pin commit in git is the way back when doorstep itself is broken ([self-hosting.md](self-hosting.md)).

## Code layout

For contributors: `cmd/doorstep` is the binary and `internal/cli` wires everything. `internal/intake` (GitHub to queue), `internal/queue`, `internal/engine` (the steps above), `internal/gates`, `internal/gitops` (pin and staging writer), `internal/argocd` and `internal/checksync` (the sync watchers, chosen per app), `internal/registry`, `internal/rollback`, `internal/locks`, `internal/notify`, `internal/delegatedmerge` (merging for an approver), `internal/api` and `internal/web` sit on `internal/core` (types) and `internal/store` (Postgres). Design decisions are in [decisions/](decisions/README.md).
