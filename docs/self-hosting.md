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

Once self-deploys work, stage them before the pin: [Staging doorstep's own deploys](#staging-doorsteps-own-deploys).

## Staging doorstep's own deploys

With staging on, production doorstep, the version already running, runs every candidate in a temporary `doorstep-stage-<id>-<nonce>` namespace before it pins it ([staging.md](staging.md)). A candidate that does not start, fails a migration on a copy of the real database, or does not serve its UI and API is stopped there, and production never runs it. Rollbacks are not staged.

Staging is opt-in, because a deploy with staging on fails at `staging.timeout` until all of the setup below exists. Put the ApplicationSet, the AppProject, the overlay and the smoke test token in place first, then add to the app entry:

```yaml kubernetes
    staging:
      enabled: true
      path: apps/doorstep-staging
    gates:
      staging:
        - type: health
          name: staging-health
        - type: job
          name: staging-smoke
          job:
            name: doorstep-staging-smoke
```

To opt out again, remove `staging` and `gates.staging`. `deploy/kustomize/examples/self-hosted-staging` is the setup to copy into your GitOps repository:

| File | What it is |
| --- | --- |
| `applicationset.yaml` | The ApplicationSet that turns each parameter file into an Application with two sources |
| `kustomization.yaml` | The staging overlay (`staging.path`, `apps/doorstep-staging` in the app entry above) |
| `database.yaml`, `restore.sh` | A throwaway Postgres that restores the newest backup dump on start |
| `smoke-test.yaml`, `smoke-token.yaml` | The smoke test Job and the token it uses |
| `config.yaml` | A copy of the production `config.yaml`, with staging on |

### Two sources

The Application renders doorstep's manifests from `deploy/kustomize/base` at the commit being deployed, the same commit the pin will write into `?ref=`, with `components/staged-doorstep` and `components/staging-safety` from that commit applied. The overlay, at the GitOps commit recorded for the run, adds only what staging needs. The overlay must not take the base itself: its `?ref=` still names the previous deploy until the pin, so it would stage the new image against the old manifests ([Apps that pin the source ref](staging.md#apps-that-pin-the-source-ref)).

Unlike the generic recipe in staging.md, the ApplicationSet always renders both sources, with no `source.pin_ref` condition. If the condition were false, the overlay would render no doorstep at all, and `staging-health` could pass on the database alone. `kustomize.components` needs Argo CD 2.10 or later.

`components/staged-doorstep` turns the base into a staged copy:

- Sets `DOORSTEP_STAGED=true`, so the copy runs in staged mode: it migrates and serves the UI, API and health endpoints, refuses writes and starts no worker, intake, poller, sweep, mirror or notifier ([ADR 0027](decisions/0027-ephemeral-staging-before-the-prod-pin.md), decision 11).
- Replaces `DOORSTEP_DATABASE_URL_FILE` with `DOORSTEP_DATABASE_URL=postgres://doorstep@doorstep-db:5432/doorstep?sslmode=disable`, the overlay's Postgres.
- Replaces the `secrets` volume with an empty directory, so the copy has no GitHub App key, OAuth secret or database password. Staged mode reads none of the credential files the configuration names.
- Mounts the ConfigMap `doorstep-staging-config` as the configuration, and drops the base's own.
- Turns off the service account token and deletes the base's ClusterRole and ClusterRoleBinding, which the staging AppProject would refuse.

The [safety profile](staging.md#safety-profile) also comes from the deployed commit, so it stays current without a `?ref=` in the overlay that the pins would never move. Its NetworkPolicies cover every pod in the namespace, but its patches reach only the doorstep source's resources, so the overlay's database and smoke test pods turn off their service account tokens themselves.

Sync waves order the run: the Namespace, the overlay's ConfigMaps (through `generatorOptions`) and the NetworkPolicies (through a patch in the ApplicationSet) are in wave `-2`, the database in `-1`, doorstep in `0`, and the smoke test runs after the sync. Without that, the database would be applied before its Namespace, the ConfigMap it mounts and the policies that isolate it.

### The configuration

`config.yaml` in the overlay is a copy of the production file, unchanged. The staged copy validates the same configuration production will load, with apps configured, and reads none of its credential files. In the example it is `examples/self-hosted/config.yaml` with the staging settings above, and a test checks that; keep your copy in step when you change the production file.

### The database

doorstep's own database here is a plain Postgres, not CloudNativePG, so the [CloudNativePG components](staging.md#cloning-the-database) do not apply. The overlay instead runs a throwaway Postgres, `doorstep-db`, and restores the newest `doorstep-*.dump` written by the `doorstep-db-backup` CronJob, the same one the `backup` gate runs:

- `restore.sh` runs from `/docker-entrypoint-initdb.d` when the Postgres container initialises its empty data directory. It picks the `doorstep-*.dump` with the newest modification time and runs `pg_restore --exit-on-error --single-transaction --no-owner --no-acl` into the database `doorstep`, owned by the role `doorstep`. Only when that succeeds does it write the marker `/var/lib/postgresql/.doorstep-restored`. If no dump exists or the restore fails, the container exits.
- The readiness probe requires the marker as well as a TCP answer. The data directory survives a container restart, and Postgres would then skip the init scripts and serve the empty database `initdb` created, so the container's command refuses to start when a data directory exists without the marker. A failed restore therefore keeps the database unready, doorstep never starts, and the run fails at `staging.timeout` instead of migrating an empty database.
- The Postgres Deployment is in sync wave `-1`. Argo CD applies doorstep's Deployment, from the other source in wave 0, only once the database is ready, so the candidate's migrations run against restored data.
- Trust authentication inside the namespace: no password exists to leak, and the safety profile's NetworkPolicies admit only the namespace's own pods.
- Data lives in an `emptyDir`, so it goes with the namespace at teardown. A restarted container in the same pod does not restore again; a new pod does.

The backups are on a PersistentVolumeClaim in the `doorstep` namespace, and a claim cannot be mounted from another namespace. The example mounts the claim's directory on the NFS server read-only, inline in the pod (`nfs:` in `database.yaml`). Replace `server` and `path` with the export and directory of your backup claim; with the NFS CSI driver, that is the StorageClass's `share` followed by `<namespace>/<claim>`. The mount is made by the kubelet, so it needs the NFS client on the nodes and no NetworkPolicy, and it carries no credential. An inline `nfs` volume is refused by the `restricted` Pod Security level, so the overlay's Namespace enforces `baseline`. That admits an inline `nfs` volume for every pod in the namespace, the candidate's included, and NFS mounts bypass NetworkPolicy: a pod there can mount whatever export the nodes may mount. The candidate is a reviewed commit of `main`, so this is the same exposure as any `baseline` namespace; restrict it further with an admission policy if your NFS server exports more than the backups. For backups in an object store, replace the volume with a download that uses a read-only key, as for CloudNativePG.

`restore.sh` relies on the backup CronJob for these:

- Dumps are custom format (`pg_dump -Fc`), named `doorstep-<anything>.dump`, directly in the claim's directory.
- A dump is written under another name, such as `doorstep-<timestamp>.dump.tmp`, and renamed to `.dump` only once it is complete. A half-written dump must never carry the `.dump` name, since the newest one is restored.
- Files are readable by uid 70 over NFS.

The CronJob `doorstep-db-backup` the example names does all of this, and also writes `last-success`, which the restore logs.

The restore is as fresh as the newest dump. For a release with migrations, the `backup` gate runs before staging, so staging restores a dump taken minutes earlier. For other releases it restores the newest one there is, which can be older. Use the Postgres major version of the production server for the image, so `pg_restore` reads its dumps.

### The smoke test

`staging-smoke` is a [`job` gate](gates.md#job) on the PostSync Job `doorstep-staging-smoke`, which runs once doorstep is ready, so its migrations have applied to the restored database. It checks `/healthz` and `/readyz`, fetches the UI's front page, and calls `GET /api/v1/apps/doorstep/deployments?limit=1` with a token, which must answer `200` (an empty history passes, as on an install whose newest dump predates its first self-deploy). It uses the Postgres image for its `wget`, so no further image is pulled. `staging-health` passes once everything in the Application is healthy.

The token must be one that production doorstep knows, because the staged copy authenticates against the restored copy of production's tokens, and sign-in is off in staged mode. Create a `viewer` token for it (`doorstep token create --name staging-smoke --role viewer`) and put it in the Secret `doorstep-staging-smoke-token`, key `token`. A token created after the newest dump is not in it: run the backup CronJob once after creating the token, and again after rotating or revoking it, or every staged deploy without migrations fails `staging-smoke` with `401` until the next migration release takes a fresh dump. `smoke-token.yaml` is a placeholder. Each run has a new namespace, so render the Secret from a source that is not bound to one namespace: an encrypted file decrypted at render time (KSOPS), an ExternalSecret against a ClusterSecretStore, or a cluster-wide sealed secret. This `viewer` token is the only credential from production in the namespace: it can only read, and nothing in the namespace has a network path out.

### Argo CD and permissions

- The staging AppProject ([staging.md](staging.md#appproject)) must list `https://github.com/sharpintelligence/doorstep.git` in `sourceRepos`, and allow `Secret` for the smoke test token, or `ExternalSecret` if that is your source. Where your Argo CD version supports a `name` on `clusterResourceWhitelist` entries, allow only `Namespace` named `doorstep-stage-*`. Give this project to no other app. The overlay needs `Deployment`, `Job`, `Service`, `ConfigMap`, `ServiceAccount`, `NetworkPolicy` and `Namespace`, all in the example project.
- Production doorstep reads the smoke test Job in each staging namespace through `components/job-gate`, which `examples/self-hosted` includes. A RoleBinding rendered by the overlay would need `RoleBinding` in the AppProject, which the example project refuses.
- Point the GitOps repository's webhook at the ApplicationSet controller, or each self-deploy waits up to three minutes for the generator.

### Checking a staged run

While a self-deploy is in `staging`, its namespace exists:

```sh
kubectl -n doorstep-stage-<id>-<nonce> logs deploy/doorstep-db | grep restore:
kubectl -n doorstep-stage-<id>-<nonce> logs deploy/doorstep
kubectl -n doorstep-stage-<id>-<nonce> logs job/doorstep-staging-smoke
```

The database log names the dump it restored. doorstep's log shows `staged mode` and the migrations it applied. When staging fails, the deployment fails before the pin with the gate or limit in its reason, and production keeps running the previous version ([When staging fails](staging.md#when-staging-fails)).

## What happens during a self-deploy

1. With staging on, the running doorstep first stages the candidate ([above](#staging-doorsteps-own-deploys)). It then pins the new digest and manifests and waits for Argo CD.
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
