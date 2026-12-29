# 0027: Ephemeral staging before the prod pin

- Status: Accepted
- Date: 2026-12-28

## Context

A merge to an app's main branch that passes its checks is deployed to production ([ADR 0001](0001-go-and-core-design.md)). Nothing runs the candidate image against production-shaped data first, so a migration that fails on real rows, or an image that cannot start with the real configuration, is found by the production rollout. Automatic rollback ([ADR 0020](0020-automatic-rollback.md)) is withheld for releases with migrations ([ADR 0015](0015-migration-aware-releases.md)), which are exactly the releases most likely to break. For doorstep's own install the cost is higher: a candidate that cannot start or migrate breaks the deployer, and a broken deployer cannot roll itself back ([ADR 0022](0022-self-hosting-follows-main.md)).

A per-release staging step closes that gap: after the merge and before the prod pin, the candidate runs in a short-lived namespace of the same cluster, against a database recovered from the latest backup, its validation gates run against it, the environment is torn down, and only then is production pinned. There is no staging before the merge; the merge stays the approval.

Constraints:

- doorstep never writes deployment state to the cluster. Its Kubernetes access is read-only apart from the opt-in backup runs of [ADR 0015](0015-migration-aware-releases.md), it holds no Argo CD token, and Argo CD is the only applier; its write targets are the GitOps repository, GitHub statuses and deployments, its own Postgres, notification endpoints and, with the backup role bound, backup Jobs and CloudNativePG Backups, checkable in review and RBAC ([ADR 0001](0001-go-and-core-design.md), decision 2; [ADR 0008](0008-kubernetes-rest-client.md)).
- The cluster is never reconciled from Postgres; git is the source of truth for desired state (ADR 0001, decision 3).
- Every check that can hold or fail a deploy is a recorded gate (ADR 0001, decision 4). Validation Jobs are user-declared PostSync hooks that doorstep only reads ([ADR 0016](0016-validation-job-gate.md)).
- One active deployment per target; every engine step is idempotent and resumes from persisted state after a crash, and every state has a deadline ([ADR 0012](0012-deployment-engine.md)).
- A staged copy of an app must have no real side effects. A staged doorstep in particular must never act on real systems: no GitHub writes, no GitOps commits, no Argo CD writes, no notifications, and no claims on the production database. The staged copy is the code under test, so its own good behaviour cannot be the only safeguard.
- Cluster-scoped components (Argo CD, CRDs, ingress controllers, cert-manager, operators) cannot be staged in a namespace of the cluster they run in.
- Apps with a database run Postgres under CloudNativePG, with backups in an object store.

## Decision

1. **Opt-in per app, after resolve and before pin.** An app with `staging.enabled: true` gets a deployment state `staging` between `resolving` and `pinning`: `resolving → staging → pinning`, plus `staging → failed` and `staging → cancelled`. Apps without staging keep `resolving → pinning`. Rollbacks never stage: they restore a version that already ran in production, and delaying recovery has no good outcome. Urgent and manual deploys stage like any deploy. Cluster-scoped components are not eligible; staging is configured per app and such apps leave it off. A promoted app synced by a check run, such as a Compose stack on a host outside the cluster, has no Application to stage, and configuration validation refuses staging for it ([ADR 0028](0028-promoted-compose-stacks-converge-from-their-deploy-branch.md)). The candidate is what the pin will deploy. For an image app it is the resolved digest. For a promoted app ([ADR 0025](0025-promoted-apps-deploy-through-forward-only-branches.md)) it is the merged `main` commit whose tree the promotion commit will carry, after `resolving` has read its content version and checked blocks ([ADR 0026](0026-promoted-app-versions-and-blocks.md)); `pinning` then writes the promotion commit. Promoted apps include most cluster-scoped components (CRDs, operators, Argo CD, ingress controllers), which is why staging stays opt-in for them as for image apps.

2. **doorstep commits a parameter file; a user-owned ApplicationSet renders the environment.** After the `→ staging` transition is persisted, doorstep commits one file, `staging/<app>/<environment>.json`, to a dedicated branch of the app's GitOps repository (`staging.branch`, default `doorstep-staging`, or `doorstep-staging-promoted` for a promoted app; configuration validation refuses the app's own `gitops.branch` or, for a promoted app, `source.branch`, the branch of that kind of any other app in the same repository, and any name under `deploy/` or `doorstep/`, the prefixes of promoted apps' deploy branches and pin pull request branches). The branch is created as an orphan whose first commit has an empty tree (Git Data API: one commit and one ref), so it holds nothing but parameter files and never inherits the production tree; the fixed root `staging/` is part of the contract with the template, and the generator and the sweep match only `staging/*/*.json`. The file is data only: app, deployment id, environment name and nonce, staging namespace, the image repository, the candidate digest and the full `repository@sha256:...` reference, the app's staging overlay path (`staging.path`), the GitOps commit of `gitops.branch` the overlay is rendered at, and the candidate's source: the app repository, the full SHA of the deployed commit and whether the app sets `gitops.pin_source_ref`. For a promoted app the file has no single image; its source is the GitOps repository, the merged `main` commit and the app's `promote.paths`, plus, for an app with `promote.images`, the list of images with the digests the promotion will pin, and the overlay commit is that same `main` commit rather than the head of a branch, because the overlay lives in the repository the candidate describes and the staged manifests must be the ones the promotion will carry. For an app with several images ([ADR 0030](0030-image-apps-deploy-several-images-as-one-version.md)) the file has the list of images with their digests instead of a single image, on a branch of its own (default `doorstep-staging-images`). Fields are only ever added to the file, so a template written for an earlier contract keeps working. An ApplicationSet in the user's GitOps repository, with a git files generator on that branch, turns each file into one Argo CD Application in the Argo CD namespace whose destination is the staging namespace and whose source is the overlay at the recorded commit. Argo CD creates and prunes everything; doorstep writes git only. Staging commits always go directly to the staging branch, also for apps whose pins use `deploy.mode: pull_request`, because a staging request changes nothing in production and the merge on the app repository is the approval. Their subject is `stage(<app>): <image>@sha256:<12 hex>` or `unstage(<app>): ...`, with the trailers `Doorstep-App`, `Doorstep-Deployment`, `Doorstep-Image` and `Doorstep-Digest`; for a promoted app it is `stage(<app>): <owner/repo>@<12 hex>`, with `Doorstep-App-Commit` in place of the image trailers. Commits on the staging branch are never pins and are never read as deploy history.

3. **Names are per run.** The environment name, used for the file, the Application and the namespace, is `<app>-stage-<deployment id>-<nonce>`, where the nonce is six random hex characters generated on entering `staging` and recorded in that transition's event data. A re-claimed deployment still in `staging` reads its nonce from the event, so it resumes with the same file and Application. Deployment ids are an identity column and are issued again after a database restore; the nonce keeps a reissued id from adopting a pre-restore file or an Application that is already synced and healthy on another candidate. A per-run name also never collides with a previous run whose namespace is still terminating, identifies the run without comparing revisions, and lets several apps stage at once. Configuration validation refuses `staging.enabled` for an app whose name leaves too little room for a 63-character namespace. The id is the global deployment id, not the per-app number people see ([ADR 0005](0005-pin-commits-and-trailers.md)): doorstep parses it back out of the environment name to find the run, and environments created before numbers existed carry an id, so the same digits must not change meaning.

4. **The template injects the candidate and forces the namespace.** The ApplicationSet template passes the file's reference to Argo CD's kustomize image override or to a Helm parameter, whichever the overlay uses; for a promoted app the candidate is the revision itself, so the template renders the overlay at the file's `main` commit with no image override, and the overlay composes the app's paths at that commit through relative references. Because promoted files have no image fields, promoted apps get an ApplicationSet of their own, and their files default to a branch of their own: the ApplicationSet controller stops creating and deleting every Application of an ApplicationSet while one of its files fails to render, so a promoted file on the image apps' branch would stall their staging until that ApplicationSet excluded it. The template also forces every namespaced resource into the staging namespace (kustomize's namespace override, or the Helm release namespace). The overlay renders exactly one `Namespace`, named after the staging namespace (kustomize's namespace transformer renames it), and the template sets `syncOptions: [FailOnSharedResource=true]`, so an Application that would take over a resource another Application tracks, such as the production `Namespace` that `deploy/kustomize/examples/self-hosted` renders, fails its sync instead of adopting it and pruning it at teardown. `CreateNamespace=true` is not used, because Argo CD never prunes namespaces it created that way. doorstep does not copy or edit manifests for staging, and the prod pin file is untouched until `pinning`.

5. **The staging overlay is a separate path the user owns.** `staging.path` names a directory in the GitOps repository that composes the app's manifests with a staging profile (decision 8). Configuration validation refuses a `staging.path` equal to `gitops.path`, or for a promoted app equal to or under one of its `promote.paths`, because the production paths carry production credentials and hostnames, and an overlay under a promoted path would be promoted with the app and could be rendered by the prod Application. For an app with `gitops.pin_source_ref` ([ADR 0005](0005-pin-commits-and-trailers.md)), production takes the manifests from `source.repo` through a remote `?ref=` that only the pin moves to the deployed commit, so at the recorded GitOps commit that ref still names the previous deploy, and Argo CD cannot change a remote ref inside an overlay. For such an app the template renders the manifests itself, as a second source of the Application, from the file's source repository at its commit, applying the staging changes to them as that source's kustomize patches, and the staging overlay holds only what staging adds. The file's flag lets one template choose between the two shapes.

6. **Staging gates target the staging Application.** Apps gain a third gate phase, `gates.staging`, default `[{name: staging-health, type: health}]`, evaluated in the `staging` state by the existing evaluator, with sticky results, timeouts, evidence and commit status mirroring (`doorstep/<app>/staging/<gate>`). Before evaluating, doorstep waits, read-only, until the run's Application exists, is synced and has no operation running. In this phase `health` and `soak` read the staging Application instead of `argocd.application`, and a `job` gate without `job.namespace` reads its PostSync Job in the staging namespace, with ADR 0016's freshness rule unchanged (a new Application has a new operation). Gate names stay unique per app across all three phases, as configuration validation already requires, because `gate_results` and `gate_reports` are keyed by deployment and gate name and results are sticky by name: a staging gate sharing a name with an after gate would have its pass read back as the after verdict. The default staging gate is therefore named `staging-health`, not `health`, and gate identity stays the name, with no change to those keys or to the report routes. The phase accepts `health`, `soak`, `job` and `external` in configuration; `checks`, `schedule` and `backup` stay before-phase types, `lock` is configured in the before phase only (decision 13 adds the staging one), and `prometheus` stays after-phase only, because its queries describe production series and a staging environment has no traffic. Time in `staging` is bounded by `staging.timeout` (default `30m`), which covers generator latency, database recovery, sync and the staging gates. A sync without hooks finishes once manifests are applied, while the database may still be recovering, so a staging-phase gate without an explicit `timeout` runs until the remaining `staging.timeout` instead of its type's default (`10m` for `health`); an explicit `timeout` still applies. A recovery that keeps failing usually leaves the `Cluster` `Progressing` rather than `Degraded`, so it fails the step when that budget runs out, not earlier.

7. **Teardown is a forward commit, and the staging branch is the list of live environments.** Every exit from `staging` transitions the deployment first and then commits the deletion of its parameter file; the ApplicationSet then deletes the Application and Argo CD prunes its resources, the Namespace included. A cancellation runs outside the engine, but `Engine.Cancelled` already runs after every cancel transaction commits and makes GitHub writes (it abandons a started deployment's pull request, [ADR 0012](0012-deployment-engine.md), decision 6); it also deletes a cancelled deployment's parameter file. A sweep is the backstop for crashes, database restores and apps removed from the configuration. It runs on startup and every five minutes on one replica at a time, elected by a lease row (`UPDATE ... WHERE next_sweep_at <= now() RETURNING`), the pattern [ADR 0010](0010-webhooks-and-polling-safety-net.md) uses for polling, not an advisory lock held across GitHub calls. It lists the files first and then reads each file's deployment fresh, deleting the file unless that deployment is in `staging` with the file's nonce; because a file is committed only after its `→ staging` transition is persisted, a deployment entering `staging` during a sweep is never mistaken for a dead one. Deletes are idempotent: a `404`, or a `409` on a stale blob after which the file is gone, counts as success, so the exiting deployment, `Engine.Cancelled` and the sweep can race. Because the transition always precedes the deletion, a crash at any point leaves at most a file the sweep removes. The deploy never waits for pruning to finish. If doorstep itself is down, environments stay until it returns; the safety profile keeps them inert meanwhile, and deleting the file by hand tears one down without doorstep.

8. **The staging safety profile lives in the overlay and the AppProject, in layers that do not depend on the staged code.**
   - *Network:* a default-deny NetworkPolicy for ingress and egress in the namespace. The app's own workloads may reach only DNS and pods inside the namespace. CloudNativePG's pods (selected by the `cnpg.io/cluster` label, which the recovery Job's pod also carries) additionally accept ingress from the operator's namespace on the instance status port (TCP 8000) and may egress to the Kubernetes API server and the backup object store, as CloudNativePG requires in default-deny namespaces. On k3s the API server rule is an `ipBlock` for the API server addresses, because the `kubernetes` Service address is translated before the policy is checked and a namespace selector does not match it.
   - *Credentials:* no production Secret is rendered into the namespace. The only secret derived from production is a read-only credential for the backup object store, used by the database recovery (decision 9). The app's own workloads run with `automountServiceAccountToken: false` and have no RoleBindings. Two exemptions are deliberate: CloudNativePG's instance pods use the per-`Cluster` ServiceAccount, Role and RoleBinding the operator creates, because the instance manager watches its `Cluster` and updates its status; and the RoleBinding of decision 12 gives doorstep's own ServiceAccount read access to Jobs.
   - *External effects:* no Ingress, Gateway route, Traefik route, Certificate or DNS record resources, so nothing requests certificates or publishes hostnames; Services are `ClusterIP`, because a `LoadBalancer` Service copied from production contends for the same k3s ServiceLB host ports, stays pending and keeps the Application `Progressing`; CronJobs are suspended; mail, webhook and other outbound integrations are disabled or pointed at nothing.
   - *Scope:* the ApplicationSet's AppProject allows destinations matching `*-stage-*` only and no cluster-scoped resource except `Namespace`. Its `namespaceResourceBlacklist` refuses Ingress, Gateway API routes, Traefik `IngressRoute`s, cert-manager `Certificate`s, external-dns `DNSEndpoint`s and CloudNativePG `Backup` and `ScheduledBackup`, so those rules hold even when an overlay forgets them. The AppProject and template are reviewed in git.
   - *Database:* the staging database is a recovered copy (decision 9), never the production instance.

9. **The staging database is recovered from the latest CloudNativePG backup by CloudNativePG.** For an app with a CloudNativePG database, the overlay declares a `Cluster` in the staging namespace with `bootstrap.recovery` from the production cluster's backups, without a recovery target, so it replays to the end of the archived WAL. With the Barman Cloud plugin, the overlay also renders a namespaced `ObjectStore` that the `externalClusters` source names. What keeps staging from writing to the production backup location is the credential: the object store key in the staging namespace is read-only, so a forgotten `backup` or plugin stanza with `isWALArchiver`, a copied `ScheduledBackup` or a production `ObjectStore` inherited from the composed manifests fails instead of writing. The overlay strips those stanzas and the AppProject refuses `Backup` and `ScheduledBackup` as further layers; `ObjectStore` itself is not refused, because plugin-based recovery needs one. Per-run namespace names mean the key cannot be pre-created or sealed for one namespace: the overlay renders it from a source that is not bound to a namespace, such as an ExternalSecret against a ClusterSecretStore or a cluster-wide sealed secret, and doorstep never handles it. The Application is not healthy, and the staging gates do not start, until the `Cluster` reports ready through Argo CD's health assessment for that resource. The candidate's migrations then run against the recovered data as they would in production. Recovery that fails, for example because no backup exists, fails the staging step and so the deploy. For a release flagged as containing migrations, the before-phase `backup` gate ([ADR 0015](0015-migration-aware-releases.md)) runs first, so staging recovers from that fresh backup when the receiver writes to the same object store. doorstep has no database-specific code for this: the recovery is part of the overlay, and doorstep observes it only through Application health.

10. **A failed staging step fails the deploy before anything is pinned.** Failures in `staging` go through the one failure choke point (ADR 0012, decision 5) with stage `staging`. The policy's action for that stage is `fail`; there are no same-pin retries, because there is no pin, and `staging` joins the stages whose failures keep their time-bounded handling under [ADR 0017](0017-retry-before-rollback.md), decision 4. Nothing was pinned, so the failure is never eligible for automatic rollback, and no block is created; the next merge or a manual deploy ([ADR 0019](0019-manual-deploys-and-cancellation.md)) tries again.

11. **doorstep stages its own self-deploys like any app, and a staged doorstep runs in staged mode.** The self-hosted install enables staging; production doorstep, the version already running, stages the candidate, so a candidate that cannot start or migrate never runs the stager. The staged copy starts with `serve --staged`, set by the overlay. Staged mode loads and validates the configuration, migrates the database and serves the web UI, the API and the health endpoints, and starts no deployment runner, intake, poller, sweep, status or deployment mirror, block mirror or notifier, opens no connection to GitHub, the registry, Kubernetes, Prometheus or notification endpoints, and refuses API writes. It starts with apps configured and without the GitHub App or a Kubernetes connection. The overlay supplies the production configuration file with every credential file replaced by a placeholder, and a `job` gate's PostSync Job checks that the candidate became ready (so its migrations applied to the recovered database), answers on its health endpoints and serves the UI and API. Staged mode is one layer of four: the staged copy also has no credentials (decision 8), no network path out of its namespace, and a database that is a recovered copy. In staged mode nothing is claimed; if staged mode were broken and the copy started its runner, it could claim only from the recovered database, including the deployment staging it, and could reach nothing real.

12. **No new Kubernetes permissions for doorstep.** Staging Applications live in the Argo CD namespace that doorstep already reads with get and watch. A `job` gate in the staging phase reads Jobs in the staging namespace through a RoleBinding to doorstep's ServiceAccount that the overlay renders into that namespace, created and deleted with it, or through the cluster-wide `components/job-gate`. doorstep's GitHub App needs nothing new: contents write on the GitOps repository covers creating the staging branch and writing and deleting files on it.

13. **A freeze holds a deployment at `staging → pinning`, recorded as a gate.** [ADR 0004](0004-freeze-locks.md) lets active deployments finish under a freeze because stopping one between pinning and syncing would leave git and the cluster mid-change. Nothing is pinned during `staging`, so that reason does not apply there. doorstep appends one gate to every app's staging phase, `{name: staging-lock, type: lock}`, evaluated after the configured staging gates have passed, with the `lock` type's evidence, sticky result and no timeout, and mirrored as `doorstep/<app>/staging/staging-lock`; so the hold is a recorded gate ([ADR 0001](0001-go-and-core-design.md), decision 4) and a held deployment shows why it is not pinning. While an app freeze or the global freeze covers the app, the gate is `pending`: the environment is torn down as usual and the deployment stays in `staging`, releasing its claim with a delay, and then moves to `pinning` without staging again. Once the configured staging gates have passed, `staging.timeout` no longer applies. The `staging-lock` pass and the `staging → pinning` transition commit in one transaction that takes the app row lock and the global-freeze advisory lock in shared mode, as the claim does (ADR 0004), and re-reads live locks in it, so a freeze whose request has succeeded is never followed by a pin from `staging`. The deployment still holds its target, so other deploys of the app wait, as they would under the freeze anyway; a rollback takes over from it as from any active deployment.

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
- Breaks "never writes deployment state to the cluster" and the property that doorstep's writes are checkable in RBAC.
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
- Creating the orphan branch takes Git Data API calls once per repository, beside the Contents API used for files. A branch created from `gitops.branch` would need only the refs API, but would inherit the production tree, whose unrelated JSON files a generator glob could match and render as bogus Applications or put the ApplicationSet into error; the fixed `staging/` root guards against that too, and the orphan keeps the branch meaning one thing.

#### An ApplicationSet plugin generator that asks doorstep's API which runs are live

Pros:
- doorstep writes nothing at all for staging.
- The list is derived from deployment state, so cleanup is automatic when a deployment leaves `staging`.
- No generator polling of git.

Cons:
- The cluster would be reconciled from Postgres, contrary to ADR 0001 decision 3.
- A new inbound authenticated route and a token for Argo CD to call doorstep.
- No record of staging runs in git; behaviour during a doorstep outage depends on how the generator treats errors.

### Manifests of apps that pin the source ref

#### Render the overlay at the recorded GitOps commit only

Pros:
- No change to the file or the template.

Cons:
- The overlay's remote `?ref=` still names the previous deploy, so the candidate image runs against the previous manifests; a change to the manifests is never staged, and a candidate that needs its new manifests fails staging or passes it against manifests production will not run.

#### doorstep moves the source ref on `gitops.branch` before staging

Pros:
- The overlay at the recorded commit already names the candidate's manifests.

Cons:
- Production's Application syncs the new manifests with the old image before staging has passed, the outcome the order `staging → pinning` exists to prevent.

#### doorstep commits a copy of the staging overlay with the ref rewritten

Pros:
- The overlay keeps composing the manifests itself, and the template is unchanged.

Cons:
- doorstep would copy and edit manifests for staging, contrary to decision 4, and the staging branch would no longer hold data only.
- A nested remote `?ref=`, such as a local base that itself takes the remote manifests, is out of reach of a rewrite of one file.

#### The file carries the candidate's commit and the template renders the manifests from it (chosen)

Pros:
- doorstep still writes data only; the template, already user-owned, decides how the commit reaches the manifests.
- The manifests staged are those of the commit the pin will write, so staging runs what production will.
- The field is additive, so templates and files of the earlier contract keep working.

Cons:
- The template gets two shapes, one with a second source from `source.repo`, needing Argo CD's `templatePatch`, and in practice an ApplicationSet per such app, since the manifests' path and the patches are the app's.
- Staging changes to resources the manifests render must be kustomize patches on that source, because a patch in the overlay cannot reach another source's resources.

### The candidate of a promoted app

#### Refuse staging for promoted apps

Pros:
- No change to the file, the template or the engine's promoted path.

Cons:
- A Renovate bump of a namespaced app with a database, such as a chart whose new version migrates its schema, reaches production untested, the case staging exists for.

#### Write the promotion commit first and stage the head of `deploy/<app>`

Pros:
- The staged tree is the promotion commit itself.

Cons:
- The prod Application tracks `deploy/<app>` and syncs the commit as soon as it is written, so production runs the candidate before staging passes.

#### Commit the candidate tree to a staging branch per app and render it from there

Pros:
- The staging Application reads a doorstep-written ref, as production does.

Cons:
- A tree commit per run on another unprotectable branch, with the workflow-file and compare-and-set handling of ADR 0025 repeated for it, to carry a tree that a `main` commit already names.

#### The file names the merged `main` commit and the app's paths, and the template renders that commit (chosen)

Pros:
- doorstep still writes data only, and the staged manifests are byte for byte what the promotion commit will carry, apart from `.github/workflows`, which Argo CD never reads.
- The engine's path is the image app's: the same state, gates, staging-lock, teardown and sweep; only the candidate fields differ.

Cons:
- Promoted files have no image fields, so a template written for image apps fails on them under `missingkey=error`, and promoted apps need an ApplicationSet of their own.
- The staging Application reads `main` at a fixed commit, the one Application of a promoted app that does not track `deploy/<app>`.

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
- The object store key in staging is read-only, so even a misconfigured overlay cannot write to the production backup location.

Cons:
- Needs a read-only credential for the object store, rendered into each per-run namespace from a source not bound to one namespace.
- In a default-deny namespace the operator and the instance pods need explicit network allowances (status port, API server), so the safety profile has a database-specific part.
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

### A freeze during staging

#### Let the deployment finish, as for other active states

Pros:
- No change to ADR 0004's rule; one behaviour for every active state.

Cons:
- A freeze taken during a 30-minute staging run still lets production be pinned afterwards, the outcome a freeze exists to prevent, for no benefit, since nothing is mid-change yet.

#### Fail the deployment

Pros:
- Simple; the target is free at once.

Cons:
- Discards a passed staging run, and nothing queues the commit again when the freeze lifts.

#### Hold at `staging → pinning` (chosen)

Pros:
- Production stays as it is during the freeze, and the commit deploys when it lifts without a person acting.

Cons:
- One more rule in the staging step, a deadline that stops applying once gates pass, and a deployment that holds its target for the length of the freeze; the staged result can be hours old when the pin happens.

## Consequences

- A broken candidate, one that fails to start, fails a migration on real data or fails its staging gates, is stopped before the prod pin, including for releases where automatic rollback is withheld. For doorstep's own install this is the main defence against a self-deploy that breaks the deployer.
- Every staged deploy takes longer by the generator latency, the database recovery, the sync and the staging gates, and holds its target meanwhile. Deploys queued behind it batch as usual ([ADR 0003](0003-queue-batching-and-urgent.md)).
- Each staged deploy runs a full copy of the app and its database in the cluster, so staging needs spare capacity, sequential per app and parallel across apps.
- doorstep's trust boundary is unchanged: it writes git and reads Applications and Jobs. What staging can create is bounded by a user-owned ApplicationSet and AppProject, which become part of installing staging, together with a staging overlay per app.
- For an app with `gitops.pin_source_ref`, staging runs the candidate's own manifests only when its template renders them from the file's source commit; an overlay that composes them through its own remote `?ref=` stages the previous deploy's manifests.
- Staging fidelity is bounded by the overlay: removing hostnames, secrets, LoadBalancer Services and outbound integrations means those paths are not tested.
- A freeze taken during staging stops the prod pin, not the staging run; the held deployment keeps its target until the freeze is lifted.
- Cleanup is guaranteed while doorstep runs, by the sweep, and possible by hand when it does not; a misconfigured ApplicationSet or a stuck finalizer still leaks a namespace, which per-run names keep from blocking later runs.
- Production data exists in each staging namespace while the run lasts, inside the same cluster and trust domain as production.
- A staging failure costs no rollback and no block; the commit's next deploy stages again.
- The engine gains a state, a gate phase and a step, the gitops package gains staging commits and the sweep, and `serve` gains staged mode.
- The schema change is larger than a new state name. The state `CHECK`s on `deployments` and `deployment_events` gain `staging`; `gate_results_phase_check` gains `staging`; the sweep's lease is a new single-row table; and the one-active-deployment invariant must cover `staging`, or a second deployment of the app could start while one is staging. `deployments_one_active_per_app` is a partial unique index over `resolving`, `pinning`, `syncing` and `verifying`, so migration `00017` creates a second partial unique index, `deployments_one_in_flight_per_app`, that also covers `staging`, and the contract migration `00021` drops the old index ([ADR 0023](0023-one-release-schema-compatibility.md), whose lint treats `DROP INDEX` as contract). Everything else widens what is accepted and is an expand step: a previous release never writes `staging`. During a rolling update the new index can refuse a previous release's transition: an old replica does not count `staging` as active, so it can claim a queued deploy or rollback of an app another replica is staging, and its `queued → resolving` transition then violates the new index. The old release surfaces that as a transient error and retries it until staging ends, which is the safe outcome the index exists for. Every reader of the state set (API, UI, metrics, rollback cancellation, notifications), which ADR 0017 lists among the costs of a new state, learns `staging`.
- A namespaced promoted app can stage its merged `main` commit before `deploy/<app>` moves, with no new state, gate phase or schema change: the candidate described by a commit instead of a digest changes the file's fields, not the mechanism. Cluster-scoped promoted apps still reach production with gates, retries and rollback but without a staging run.
