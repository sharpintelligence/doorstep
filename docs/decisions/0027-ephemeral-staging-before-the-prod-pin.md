# 0027: Ephemeral staging before the prod pin

- Status: Proposed
- Date: 2026-12-04

## Context

A merge to an app's main branch that passes its checks is deployed to production ([ADR 0001](0001-go-and-core-design.md)). Nothing runs the candidate image against production-shaped data first, so a migration that fails on real rows, or an image that cannot start with the real configuration, is found by the production rollout. Automatic rollback ([ADR 0020](0020-automatic-rollback.md)) is withheld for releases with migrations ([ADR 0015](0015-migration-aware-releases.md)), which are exactly the releases most likely to break. For doorstep's own install the cost is higher: a candidate that cannot start or migrate breaks the deployer, and a broken deployer cannot roll itself back ([ADR 0022](0022-self-hosting-follows-main.md)).

A per-release staging step closes that gap: after the merge and before the prod pin, the candidate digest runs in a short-lived namespace of the same cluster, against a database recovered from the latest backup, its validation gates run against it, the environment is torn down, and only then is production pinned. There is no staging before the merge; the merge stays the approval.

Constraints:

- doorstep never writes to the cluster. Its Kubernetes access is read-only, it holds no Argo CD token, and Argo CD is the only applier; its write targets are the GitOps repository, GitHub statuses and deployments, its own Postgres and notification endpoints, checkable in review and RBAC ([ADR 0001](0001-go-and-core-design.md), decision 2; [ADR 0008](0008-kubernetes-rest-client.md)).
- The cluster is never reconciled from Postgres; git is the source of truth for desired state (ADR 0001, decision 3).
- Every check that can hold or fail a deploy is a recorded gate (ADR 0001, decision 4). Validation Jobs are user-declared PostSync hooks that doorstep only reads ([ADR 0016](0016-validation-job-gate.md)).
- One active deployment per target; every engine step is idempotent and resumes from persisted state after a crash, and every state has a deadline ([ADR 0012](0012-deployment-engine.md)).
- A staged copy of an app must have no real side effects. A staged doorstep in particular must never act on real systems: no GitHub writes, no GitOps commits, no Argo CD writes, no notifications, and no claims on the production database. The staged copy is the code under test, so its own good behaviour cannot be the only safeguard.
- Cluster-scoped components (Argo CD, CRDs, ingress controllers, cert-manager, operators) cannot be staged in a namespace of the cluster they run in.
- Databases are Postgres clusters run by CloudNativePG with backups in an object store.

## Decision

1. **Opt-in per app, after resolve and before pin.** An app with `staging.enabled: true` gets a deployment state `staging` between `resolving` and `pinning`: `resolving → staging → pinning`, plus `staging → failed` and `staging → cancelled`. Apps without staging keep `resolving → pinning`. Rollbacks never stage: they restore a digest that already ran in production, and delaying recovery has no good outcome. Urgent and manual deploys stage like any deploy. Cluster-scoped components are not eligible; staging is configured per app and such apps leave it off.

2. **doorstep commits a parameter file; a user-owned ApplicationSet renders the environment.** On entering `staging`, doorstep commits one file, `<app>/<deployment id>.json`, to a dedicated branch of the app's GitOps repository (`staging.branch`, default `doorstep-staging`, created from `gitops.branch` when missing). The file is data only: app, deployment id, environment name, staging namespace, the image repository, the candidate digest and the full `repository@sha256:...` reference, the app's staging overlay path (`staging.path`) and the GitOps commit of `gitops.branch` the overlay is rendered at. An ApplicationSet in the user's GitOps repository, with a git files generator on that branch, turns each file into one Argo CD Application in the Argo CD namespace whose destination is the staging namespace and whose source is the overlay at the recorded commit. Argo CD creates and prunes everything; doorstep writes git only. Staging commits always go directly to the staging branch, also for apps whose pins use `deploy.mode: pull_request`, because a staging request changes nothing in production and the merge on the app repository is the approval. Their subject is `stage(<app>): <image>@sha256:<12 hex>` or `unstage(<app>): ...`, with the trailers `Doorstep-App`, `Doorstep-Deployment`, `Doorstep-Image` and `Doorstep-Digest`. Commits on the staging branch are never pins and are never read as deploy history.

3. **Names are per deployment.** The Application and the namespace are both `<app>-stage-<deployment id>`. A per-deployment name never collides with a previous run whose namespace is still terminating, identifies the run without comparing revisions, and lets several apps stage at once. Configuration validation refuses `staging.enabled` for an app whose name leaves the namespace longer than 63 characters.

4. **The candidate digest is injected by the template.** The ApplicationSet template passes the file's reference to Argo CD's kustomize image override or to a Helm parameter, whichever the overlay uses. doorstep does not copy or edit manifests for staging, and the prod pin file is untouched until `pinning`.

5. **The staging overlay is a separate path the user owns.** `staging.path` names a directory in the GitOps repository that composes the app's manifests with a staging profile (decision 8). Configuration validation refuses a `staging.path` equal to `gitops.path`, because the production path carries production credentials and hostnames.

6. **Staging gates target the staging Application.** Apps gain a third gate phase, `gates.staging`, default `[health]`, evaluated in the `staging` state by the existing evaluator, with sticky results, timeouts, evidence and commit status mirroring (`doorstep/<app>/staging/<gate>`). Before evaluating, doorstep waits, read-only, until the Application `<app>-stage-<deployment id>` exists, is synced and has no operation running. In this phase `health` and `soak` read the staging Application instead of `argocd.application`, and a `job` gate without `job.namespace` reads its PostSync Job in the staging namespace, with ADR 0016's freshness rule unchanged (a new Application has a new operation). The phase accepts `health`, `soak`, `job` and `external`; `checks`, `lock`, `schedule` and `backup` stay before-phase types and `prometheus` stays after-phase only, because its queries describe production series and a staging environment has no traffic. Time in `staging` is bounded by `staging.timeout` (default `30m`), which covers generator latency, database recovery, sync and the staging gates.

7. **Teardown is a forward commit, and the staging branch is the list of live environments.** Every exit from `staging` transitions the deployment first and then commits the deletion of its parameter file; the ApplicationSet then deletes the Application and Argo CD prunes its resources, the Namespace included. A sweep, run under a Postgres advisory lock by whichever replica holds it, on startup and every five minutes, deletes every parameter file whose deployment is not in `staging`, or does not exist. Because the transition always precedes the deletion, a crash at any point leaves at most a file the sweep removes: after a successful or failed staging step, after a cancellation (which runs outside the engine and cannot commit), after a database restore, or after an app is removed from the configuration. A re-claimed deployment still in `staging` finds its file by name and resumes waiting. The deploy never waits for pruning to finish. If doorstep itself is down, environments stay until it returns; the safety profile keeps them inert meanwhile, and deleting the file by hand tears one down without doorstep.

8. **The staging safety profile lives in the overlay and the AppProject, in layers that do not depend on the staged code.**
   - *Network:* a default-deny NetworkPolicy for ingress and egress in the namespace, allowing only DNS, traffic inside the namespace, and egress to the backup object store for the database pods.
   - *Credentials:* no production Secret is rendered into the namespace. The only secret derived from production is a read-only credential for the backup object store, used by the database recovery. Workloads run with `automountServiceAccountToken: false` and no RoleBindings of their own.
   - *External effects:* no Ingress, Gateway route, Certificate or DNS record resources, so nothing requests certificates or publishes hostnames; CronJobs are suspended; mail, webhook and other outbound integrations are disabled or pointed at nothing.
   - *Scope:* the ApplicationSet's AppProject allows destinations matching `*-stage-*` only, permits no cluster-scoped resource except `Namespace`, and is reviewed in git like the template.
   - *Database:* the staging database is a recovered copy (decision 9), never the production instance.

9. **The staging database is recovered from the latest CloudNativePG backup by CloudNativePG.** For an app with a CloudNativePG database, the overlay declares a `Cluster` in the staging namespace with `bootstrap.recovery` from the production cluster's backups, without a recovery target, so it replays to the end of the archived WAL. The staging `Cluster` has no backup or WAL archiving configuration, so it can never write to the production backup location. The Application is not healthy, and the staging gates do not start, until the `Cluster` reports ready through Argo CD's health assessment for that resource. The candidate's migrations then run against the recovered data as they would in production. Recovery that fails, for example because no backup exists, fails the staging step and so the deploy. For a release flagged as containing migrations, the before-phase `backup` gate ([ADR 0015](0015-migration-aware-releases.md)) runs first, so staging recovers from that fresh backup when the receiver writes to the same object store. doorstep has no database-specific code for this: the recovery is part of the overlay, and doorstep observes it only through Application health.

10. **A failed staging step fails the deploy before anything is pinned.** Failures in `staging` go through the one failure choke point (ADR 0012, decision 5) with stage `staging`. The policy's action for that stage is `fail`; there are no same-pin retries, because there is no pin. Nothing was pinned, so the failure is never eligible for automatic rollback, and no block is created; the next merge or a manual deploy ([ADR 0019](0019-manual-deploys-and-cancellation.md)) tries again.

11. **doorstep stages its own self-deploys like any app, and a staged doorstep runs in staged mode.** The self-hosted install enables staging; production doorstep, the version already running, stages the candidate, so a candidate that cannot start or migrate never runs the stager. The staged copy starts with `serve --staged`, set by the overlay. Staged mode loads and validates the configuration, migrates the database and serves the web UI, the API and the health endpoints, and starts no deployment runner, intake, poller, sweep, status or deployment mirror, block mirror or notifier, opens no connection to GitHub, the registry, Kubernetes, Prometheus or notification endpoints, and refuses API writes. It starts with apps configured and without the GitHub App or a Kubernetes connection. The overlay supplies the production configuration file with every credential file replaced by a placeholder, and a `job` gate's PostSync Job checks that the candidate became ready (so its migrations applied to the recovered database), answers on its health endpoints and serves the UI and API. Staged mode is one layer of four: the staged copy also has no credentials (decision 8), no network path out of its namespace, and a database that is a recovered copy, so its in-flight deployments, including the one staging it, are claimed from the copy and cannot reach anything real.

12. **No new Kubernetes permissions for doorstep.** Staging Applications live in the Argo CD namespace that doorstep already reads with get and watch. A `job` gate in the staging phase reads Jobs in the staging namespace through a RoleBinding to doorstep's ServiceAccount that the overlay renders into that namespace, created and deleted with it, or through the cluster-wide `components/job-gate`. doorstep's GitHub App needs nothing new: contents write on the GitOps repository covers creating the staging branch and writing and deleting files on it.

## Options considered

### Creating and tearing down the environment

#### doorstep applies the manifests itself

Pros:
- No dependency on Argo CD features beyond what doorstep already reads.
- Fastest: no git round trip or generator polling.
- doorstep controls the exact lifecycle and can delete everything it created.

Cons:
- Breaks ADR 0001 decision 2: doorstep would hold cluster write credentials, and creating namespaces plus arbitrary namespaced resources, RoleBindings included, is close to cluster-admin.
- `internal/kube` would gain write methods, contrary to ADR 0008.
- Argo CD would not know the resources, so pruning, health and drift are doorstep's to reimplement.
- Cleanup depends on doorstep being alive and correct; a crash between create and delete leaks resources only doorstep can find.
- What staging deploys is no longer reviewable in git.

#### doorstep creates an Argo CD Application per run through the Kubernetes API

Pros:
- One write verb on one resource type in one namespace, simple to describe.
- Argo CD applies, prunes and assesses health, and the Application finalizer cascades deletion.
- No git commits and no generator latency.

Cons:
- An Application can deploy anything its AppProject allows, so `create` on Applications is effectively cluster write power bounded only by the project.
- Breaks "never writes to the cluster" and the property that doorstep's writes are checkable in RBAC.
- doorstep would author whole Application specs (project, destination, sync policy, sources), configuration it then owns for every app.
- No audit trail of staging runs in git.

#### doorstep commits whole Application manifests to a directory synced by an app-of-apps Application

Pros:
- Git-only writes; Argo CD applies and prunes.
- No ApplicationSet controller needed.
- Every run is visible in git.

Cons:
- doorstep authors whole Application specs, so a bug in doorstep can point an Application at any destination its project allows.
- The template lives in doorstep's configuration instead of next to the manifests it renders.
- Pruning depends on the parent Application's prune and cascade settings, which are easy to get wrong.

#### doorstep commits a parameter file per run, rendered by a user-owned ApplicationSet (chosen)

Pros:
- Git-only writes; Argo CD stays the only applier; nothing in ADR 0001 decision 2 or ADR 0008 changes.
- doorstep writes data, not specs: the template and the AppProject that bound what staging can create are user-owned and reviewed in git.
- Deleting the file deletes the environment, with or without doorstep, and the staging branch lists every live environment, which makes crash cleanup a comparison between git and Postgres.
- Works for kustomize and Helm overlays, since the template decides how the reference is injected.
- A dedicated branch keeps staging commits out of the history of `gitops.branch` and away from pin parsing and branch protection on it.

Cons:
- Depends on Argo CD's ApplicationSet controller and git files generator.
- Generator polling adds latency (three minutes by default) unless the GitOps repository's webhook also reaches the ApplicationSet controller.
- Template correctness is the user's: a policy that does not delete, a missing resources finalizer or a Namespace left out of the managed resources leaks environments.
- Two commits per staged deploy, and the staging branch grows forever, since doorstep never rewrites it.
- Repositories whose rulesets cover every branch must exempt the staging branch.

#### An ApplicationSet plugin generator that asks doorstep's API which runs are live

Pros:
- doorstep writes nothing at all for staging.
- The list is derived from deployment state, so cleanup is automatic when a deployment leaves `staging`.
- No generator polling of git.

Cons:
- The cluster would be reconciled from Postgres, contrary to ADR 0001 decision 3.
- A new inbound authenticated route and a token for Argo CD to call doorstep.
- No record of staging runs in git; behaviour during a doorstep outage depends on how the generator treats errors.

### Where staging sits in a deployment

#### A gate type that creates the environment

Pros:
- No new state; reuses the gate framework end to end.

Cons:
- Gates read and never write; a gate committing to git breaks the evaluator's model and its 30 second call cap.
- Before gates run while the deployment is still `queued`, before the digest is resolved, and a before gate that occupies the cluster for half an hour defeats the point of keeping waiting deployments out of flight.

#### Separate `<app>-staging` and `<app>` apps

Pros:
- Works today with no change: each app deploys independently.

Cons:
- Nothing orders them: production deploys at the same time as staging, so staging protects nothing.
- A permanent staging environment, its data drifting from production between deploys.

#### An engine state `staging` with its own gate phase (chosen)

Pros:
- Production is pinned only after staging passes; the order is enforced by the state machine.
- The deployment is in flight while staging, so the target's lock, cancellation, deadlines and resumption apply as in every other state.
- Staging gates are recorded, mirrored and shown like other gates.

Cons:
- A new state and gate phase: a migration that widens the state `CHECK`s, and every reader of states and phases learns them.
- A deploy holds its target for the length of staging, delaying the next one.

### Bootstrapping the database

#### CloudNativePG recovery from the latest backup in the object store (chosen)

Pros:
- Exercises the real migration path on real data, close to current with WAL replay.
- Uses CloudNativePG's own bootstrap; doorstep has no database code.
- Reads backups, never the production instance, and also tests that backups restore.
- The staging cluster has no archiving, so it cannot write to the production backup location.

Cons:
- Needs a read-only credential for the object store in the staging namespace.
- Recovery time grows with database size and WAL since the last base backup, and counts against `staging.timeout`.
- Fails when no backup exists, which fails the deploy.
- Copies production data into a second namespace for the length of a run.

#### `pg_basebackup` from the live production cluster

Pros:
- The freshest possible copy; no object store needed.

Cons:
- Needs replication credentials for production and a network path from staging to the production database, the opposite of the safety profile.
- Puts load on the production instance during every deploy.

#### Volume snapshot recovery

Pros:
- Fast for large databases.

Cons:
- Needs CSI snapshot support, which common homelab storage lacks. Overlays whose backups are snapshots can still use it, since the recovery source is the overlay's choice.

#### An empty database migrated from scratch

Pros:
- Fast, no credentials, no data copied.

Cons:
- Does not test what production would hit: migrations on real rows, constraints on existing data, backfill times.

### Keeping a staged doorstep off real systems

#### Rely on staged mode alone

Pros:
- One flag, simple to reason about.

Cons:
- Staged mode is part of the candidate under test; a bug in the candidate is precisely what staging exists to catch.

#### Rely on the environment alone (no credentials, no egress, a recovered database)

Pros:
- Holds whatever the candidate's code does.

Cons:
- A staged doorstep without staged mode tries to resume the recovered database's in-flight deployments and to reach GitHub and Argo CD, filling its logs and its copy of the history with failures, and would refuse to start with apps configured and no credentials.

#### Both (chosen)

Pros:
- Staged mode keeps the staged copy quiet and lets it start with the real configuration; the environment makes it harmless if staged mode is broken.

Cons:
- A doorstep-specific runtime mode to keep correct, and a staging overlay for doorstep that differs from production in configuration.

## Consequences

- A broken candidate, one that fails to start, fails a migration on real data or fails its staging gates, is stopped before the prod pin, including for releases where automatic rollback is withheld. For doorstep's own install this is the main defence against a self-deploy that breaks the deployer.
- Every staged deploy takes longer by the generator latency, the database recovery, the sync and the staging gates, and holds its target meanwhile. Deploys queued behind it batch as usual ([ADR 0003](0003-queue-batching-and-urgent.md)).
- Each staged deploy runs a full copy of the app and its database in the cluster, so staging needs spare capacity, sequential per app and parallel across apps.
- doorstep's trust boundary is unchanged: it writes git and reads Applications and Jobs. What staging can create is bounded by a user-owned ApplicationSet and AppProject, which become part of installing staging, together with a staging overlay per app.
- Staging fidelity is bounded by the overlay: removing hostnames, secrets and outbound integrations means those paths are not tested.
- Cleanup is guaranteed while doorstep runs, by the sweep, and possible by hand when it does not; a misconfigured ApplicationSet or a stuck finalizer still leaks a namespace, which per-deployment names keep from blocking later runs.
- Production data exists in each staging namespace while the run lasts, inside the same cluster and trust domain as production.
- A staging failure costs no rollback and no block; the commit's next deploy stages again.
- The engine gains a state, a gate phase and a step, the gitops package gains staging commits and the sweep, and `serve` gains staged mode. The state requires a migration that only widens the state `CHECK`s, an expand step under [ADR 0023](0023-one-release-schema-compatibility.md).
- The parameter file describes the candidate as data, so a candidate described by a manifest revision instead of a digest changes the file's fields, not the mechanism.
