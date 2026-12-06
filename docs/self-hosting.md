# Self-hosting

doorstep can deploy its own upgrades like any other app: every merge into `main` goes through the queue, gates and history. This needs your GitHub App installed on the repository doorstep follows, so it is for the project's own install and for forks that build their own images. Other installs upgrade by bumping the release ([install.md](install.md#upgrading)).

## Setup

CI pushes `ghcr.io/sharpintelligence/doorstep:<commit sha>` for every commit on `main`, and its `image` check passes only after the push. A weekly job deletes image versions tagged only with a commit SHA once they are older than 90 days, always keeping the 20 newest; versions with a release tag or any other tag are never deleted, so a pin on a recent commit or a release still rolls back. A GitOps pin on a SHA image older than 90 days and outside the newest 20 cannot be rolled back to; pin a release tag for long-lived rollbacks. The same job then deletes untagged versions older than 90 days that no remaining tagged version references: the per-architecture and attestation manifests of pruned images. It never deletes an untagged image index (manifest list), so a pin by digest on an index whose tag later moved keeps working. It reads the remaining images' manifests from ghcr.io first, following nested indexes up to five levels deep, and if any read fails, deletes no untagged versions and the job fails. GHCR has no OCI referrers API, so signatures and attestations are kept through their tagged `sha256-<digest>` fallback tags: those are surviving tagged versions, and the manifests they list count as referenced. The read is a snapshot, so a push that reuses an old untagged manifest while the job runs can lose it. Run the workflow manually with `dry_run=true` (workflow_dispatch) and read the orphan list before the first scheduled run, which deletes for real. `deploy/kustomize/examples/self-hosted` is a complete overlay; its app entry is:

```yaml kubernetes
apps:
  - name: doorstep
    source:
      repo: sharpintelligence/doorstep
      required_checks: [check, lint-manifests, image]
    image:
      repository: ghcr.io/sharpintelligence/doorstep
    gitops:
      repo: example-user/homelab
      path: apps/doorstep
      pin_source_ref: true
    argocd:
      sync_timeout: 15m
    migrations:
      paths: [internal/store/migrations/**]
      trailer: true
    gates:
      before:
        - type: checks
        - type: backup
          cronjob: doorstep/doorstep-db-backup
      after:
        - type: health
        - type: soak
          duration: 10m
    auto_rollback: true
```

The `backup` gate runs your database's existing backup before a release with migrations is pinned, and holds it until the backup succeeds ([gates.md](gates.md#backup)). The overlay names a CronJob `doorstep-db-backup` in the `doorstep` namespace and binds `components/backup-gate` there; point it at your own backup CronJob, or use `cnpg: <namespace>/<cluster>` for a CloudNativePG database, with the RoleBinding in that namespace.

In your copy of the overlay, point `resources` and `components` at the repository, at a commit of `main`: `github.com/sharpintelligence/doorstep//deploy/kustomize/base?ref=<full commit SHA>`. With `pin_source_ref`, each self-deploy sets every such `?ref=` to the deployed commit in the same pin commit as the digest ([configuration.md](configuration.md#pinning-the-source-ref)), so a change to `deploy/kustomize` ships with the image and a rollback or a reverted pin commit restores both.

The Argo CD Application for the overlay needs automated sync with self-heal, so the escape hatch below works without doorstep.

To stage self-deploys ([staging.md](staging.md)), give doorstep a staging overlay that does not take `deploy/kustomize/base` itself: with `pin_source_ref`, its ApplicationSet renders the base from the deployed commit, as [Apps that pin the source ref](staging.md#apps-that-pin-the-source-ref) shows, and the staging AppProject must list `https://github.com/sharpintelligence/doorstep.git` in `sourceRepos`. An overlay that composed the base through its own `?ref=` would stage the new image against the previous deploy's manifests.

## What happens during a self-deploy

1. The running doorstep pins the new digest and manifests and waits for Argo CD.
2. The rolling update starts a new pod next to the old one. It migrates the database and only then becomes ready; the old version keeps working on the migrated schema.
3. The old pod stops and hands over; the new one resumes the deployment from Postgres and runs `health` and the 10-minute `soak`. Its log shows `deployment resumed` with the old pod as `previous_holder`, then `soak started` with the soak's `deadline` ([log lines](operating.md#following-a-deploy-in-the-logs)). The old pod records itself as the holder only from the release that added `previous_holder`, so the first upgrade onto that release, and the first upgrade after running an older one, log `deployment resumed` without it.

Only the new version can finish the soak, so `succeeded` proves the new engine works. A new version that never becomes ready leaves the old pod serving, and the old engine fails and rolls back the deploy. Automatic rollback is withheld for releases with migrations; the `backup` gate has taken a backup before they were pinned.

While doorstep works, roll back like any app: `doorstep rollback doorstep`.

## Escape hatch

When doorstep itself is broken, revert its pin in git; Argo CD restores the previous version without doorstep.

1. If the API still answers, stop it acting on itself:

   ```sh
   doorstep cancel <deployment-id> --reason "reverting by hand"
   doorstep lock doorstep --reason "self-deploy reverted by hand"
   ```

2. Revert the pin commit in the GitOps repository:

   ```sh
   git log -n 1 --all-match --grep '^Doorstep-App: doorstep$' --grep '^Doorstep-Kind: deploy$'
   git revert <pin-commit> && git push
   ```

3. Once the old version is up, block the bad release (`doorstep block doorstep <sha> --reason ...`, and the same for its digest) so it is not queued again, and `doorstep unlock doorstep` once a fix is merged.

If the previous version refuses to start with `database schema is newer than this doorstep binary`, the release cannot be reverted: roll forward to a fix, or restore the backup the `backup` gate took and then revert. Releases before migration `00012` cannot run on a newer schema at all, so going back across it also needs that backup.
