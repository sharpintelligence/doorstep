# Self-hosting

doorstep can deploy itself like any other app: every merge into `main` goes through the queue, gates and history, and is pinned in the GitOps repository Argo CD applies. Decisions: [ADR 0022](decisions/0022-self-hosting-follows-main.md), [ADR 0023](decisions/0023-one-release-schema-compatibility.md).

## Who can use it

Following a repository needs its GitHub App installed there ([github-app.md](github-app.md)): webhooks, check runs and statuses all come through it. That covers the project's own install on `sharpintelligence/doorstep`, and forks that publish their own images with the same tag scheme and follow them with their own App. Other installs upgrade by bumping the overlay's `?ref=` and image digest together, by hand or with a dependency bot ([install.md](install.md#upgrades)).

## Image tags and the followed branch

CI's `image` job pushes `ghcr.io/sharpintelligence/doorstep:<40-character commit SHA>` for every commit on `main`, and doorstep deploys `image:<commit SHA>` for the branch head, so every merge deploys. `image` is a required check and passes only once the image is pushed. Nothing in code or config is special to self-hosting. Version tags (`:vX.Y.Z`, [releasing.md](releasing.md#image-tags)) are for other installs. Batching applies as usual: merges that land while a deploy is queued collapse to the newest.

## Configuration

`deploy/kustomize/examples/self-hosted` is a complete overlay. Its `config.yaml`:

```yaml
apps:
  - name: doorstep
    source:
      repo: sharpintelligence/doorstep
      branch: main
      required_checks: [check, lint-manifests, image]
    image:
      repository: ghcr.io/sharpintelligence/doorstep
    gitops:
      repo: example-user/homelab
      path: apps/doorstep
    argocd:
      sync_timeout: 15m
    migrations:
      trailer: true
    gates:
      after:
        - type: health
        - type: soak
          duration: 10m
    auto_rollback: true
    notify: [ops]
```

- `required_checks` are jobs in `.github/workflows/ci.yml`.
- `gitops.path` is the directory holding this overlay; the kustomize pin edits the same `images` entry [install.md](install.md#pinning-the-image) has you set.
- `sync_timeout: 15m` covers the 300-second startup probe plus image pulls and Argo CD's reconcile interval.
- `migrations.trailer` flags releases with migrations: pull requests adding one carry `Doorstep-Migration: true` in the squash-merge message ([CONTRIBUTING.md](../CONTRIBUTING.md#database-migrations)). A batch is flagged if any commit since the previous enqueued deploy migrated.
- The `soak` gate is what proves the new engine works ([below](#what-happens-during-a-self-deploy)).
- The image is public, so no registry credentials.

doorstep pins only the digest. A merge that changes `deploy/kustomize/base` also needs the overlay's `?ref=` bumped by hand to a deployed commit.

The Argo CD Application lives in `argocd`, outside the overlay (whose `namespace: doorstep` would move it). Automated sync with self-heal is what lets the escape hatch work without doorstep:

```yaml kubernetes
apiVersion: argoproj.io/v1alpha1
kind: Application
metadata:
  name: doorstep
  namespace: argocd
spec:
  project: default
  source:
    repoURL: https://github.com/example-user/homelab.git
    targetRevision: main
    path: apps/doorstep
  destination:
    server: https://kubernetes.default.svc
    namespace: doorstep
  syncPolicy:
    automated:
      prune: true
      selfHeal: true
```

`argocd.application` defaults to the app name and `argocd.namespace` to `argocd`, matching this Application.

## What happens during a self-deploy

1. A merge lands; CI pushes `:<sha>`; intake waits for the required checks and queues the deploy.
2. The running (old) doorstep resolves the digest, pins it in `apps/doorstep/kustomization.yaml` and waits in `syncing`.
3. Argo CD applies the new pod template. The base's `RollingUpdate` (`maxUnavailable: 0`, `maxSurge: 1`) starts a new pod, which migrates the database and only then becomes ready. The old pod keeps its claim on the deployment.
4. Kubernetes stops the old pod. Its shutdown releases the claim; the new engine claims the deployment and resumes the sync wait from Postgres without re-pinning ([engine.md](engine.md#resuming-a-sync-wait)). If the old pod dies uncleanly, its lease expires after 60 seconds first.
5. The new engine sees the Application synced and healthy and runs the `health` and `soak` gates.

Only the new engine can finish the soak, so `succeeded` proves the new engine works, not just that its pod passed readiness.

## Safeguards

- **Rolling update, never `Recreate`.** A new version that never becomes ready (crash, no Postgres, failed migration) leaves the old pod serving, and the old engine fails the deploy after its retries. Tests in `deploy/kustomize` fail if the strategy or readiness probe changes.
- **One-release schema compatibility.** The old pod, and a reverted previous version, run against the migrated schema in compatibility mode ([database.md](database.md#compatibility-across-one-release)).

  > **The release that introduces migration `00012` has no way back.** Binaries before it refuse any newer schema, so during that upgrade a restarting old pod crashloops (the rollout still completes once the new pod is ready) and the escape hatch cannot restore the previous version. Take a database backup first; if it goes wrong, restore it, then revert the pin commit.
- **A reverted pin is never recorded as a success.** Before `succeeded`, the engine re-reads the pin. If it no longer holds the deployment's digest (pin reverted or edited), the deploy fails with class `unknown` and is not eligible for automatic rollback ([engine.md](engine.md#confirming-the-pin)). Failed deployments are never rollback targets.
- **Automatic rollback, within limits.** With `auto_rollback: true`, a failed sync or after gate is rolled back by whichever engine is running, usually the old one. It is withheld across releases flagged as migrating ([rollback.md](rollback.md#automatic-rollbacks-and-migrations)); roll back by hand with `--confirm-migration-rollback` once you know the previous release runs on the new schema. It cannot help when the new pod is ready but its engine is broken; that is what the escape hatch is for.

While doorstep works, roll back like any app: `doorstep rollback doorstep`.

## Escape hatch

Argo CD applies whatever git says, so reverting the pin commit restores the previous digest without doorstep.

1. **If the API answers**, cancel the self-deploy and freeze the app so nothing newer starts:

   ```sh
   doorstep cancel <deployment-id> --reason "broken self-deploy; reverting by hand"
   doorstep lock doorstep --reason "self-deploy reverted by hand"
   ```

2. **Revert the pin commit.** The web UI and `GET /api/v1/deployments/{id}` show it; without doorstep, find it by its trailers ([gitops.md](gitops.md)):

   ```sh
   git log -n 1 --all-match --grep '^Doorstep-App: doorstep$' --grep '^Doorstep-Kind: deploy$'
   git revert <pin-commit>
   git push
   ```

   Automated sync applies it; otherwise run `argocd app sync doorstep` or `kubectl apply -k apps/doorstep`. If the release migrated, the previous binary logs a compatibility-mode warning; that is expected.

3. **Clean up.** If the deployment is still active, the restored engine resumes it and fails it with `the GitOps repository no longer pins <digest>`. To finish sooner and keep the history explicit:

   - `doorstep cancel <deployment-id>` if still active (finished ones answer `not_cancellable`);
   - block the bad release so it is not re-queued or chosen as a rollback target: `doorstep block doorstep <commit-sha> --reason "..."` and `doorstep block doorstep <digest> --reason "..."`;
   - `doorstep unlock doorstep` once a fix is merged.

If the previous binary refuses to start with `database schema is newer than this doorstep binary`, it predates migration `00012` or the release raised the compatibility floor. Do not lower the floor by hand: roll forward to a fix, or restore the pre-upgrade backup and then revert.

## Dogfooding releases

Before tagging, confirm the commit's self-deploy succeeded ([releasing.md](releasing.md#dogfooding)).
