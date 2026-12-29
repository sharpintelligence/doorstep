# 0016: The validation Job gate reads a PostSync hook

- Status: Accepted
- Date: 2026-12-09

## Context

Teams want to run their own validation after a deploy (smoke tests, API checks, browser tests) as a per-app Kubernetes Job, use its exit status as an after gate and link its logs. A failed validation should roll back like any failed gate.

[ADR 0001](0001-go-and-core-design.md), decision 2, makes git the only thing doorstep writes and Argo CD the only applier, checkable in the RBAC manifests. Running a Job seems to need a write. [ADR 0008](0008-kubernetes-rest-client.md) keeps `internal/kube` GET-only and records every new resource doorstep reads in an ADR.

Argo CD runs hooks only during a sync operation, and its automated sync starts one only when a resource it compares differs from git. Hooks are excluded from that comparison, so a deploy whose only change is a hook (typically the promotion that adds the validation Job) or anything Argo CD does not render reaches its pin `Synced` with no operation, and the hook never runs. Waiting for a run that cannot come ends in the gate's timeout, which counts as version-caused and rolls back and blocks a version that did nothing wrong.

Other constraints: the syncing step finishes only once the Application is synced to a revision containing the pin (for a promoted app, exactly its promotion commit or, for a rollback that wrote no commit, the head it found, [ADR 0025](0025-promoted-apps-deploy-through-forward-only-branches.md)) with no operation `Running`; the health gate fails an Application `Degraded` for a minute; gate state lives in evidence; evidence is shown in the UI and mirrored to GitHub; a rollback must be held back by nothing but Argo CD.

## Decision

- **The validation Job is a user-declared Argo CD PostSync hook.** The app's GitOps manifests contain a Job with a fixed `metadata.name` and `argocd.argoproj.io/hook: PostSync` (or Helm's `post-install`/`post-upgrade`, which Argo CD maps to PostSync). Argo CD creates it after every sync once synced resources are healthy, and with the default `BeforeHookCreation` delete policy replaces the previous run. doorstep writes no manifests and creates nothing.
- **doorstep reads the `batch/v1` Job with one `GET` per evaluation** (`/apis/batch/v1/namespaces/{ns}/jobs/{name}`) through `internal/jobs`, which imports only `internal/kube`. `internal/kube` has no write methods. `gates` owns the `JobReader` port and `gates.Job`; `cli` adapts them, and `gates.RegisterJobGate` registers the type separately from `RegisterBuiltins`.
- **Gate type `job`**, after and staging phases ([ADR 0027](0027-ephemeral-staging-before-the-prod-pin.md); in the staging phase a gate without `job.namespace` reads its Job in the run's staging namespace), metrics kind `job`, default timeout `10m`, configured with `job: {namespace, name, logs_url}`.
- **Verdict rules.** A Job that is not a PostSync hook fails at once. A Job that is not fresh (below) never passes. `Complete=True` on a fresh Job passes; `Failed=True` fails with the condition's reason and message. Not found, being deleted, stale, suspended or still active is `pending` until the timeout, unless Argo CD reached the pin without a sync (below). While Argo CD cannot reach a repository the gate is `pending` whatever the Job shows, because the operation it is judged against may be an errored sync that ran no hooks ([ADR 0017](0017-retry-before-rollback.md), decision 4). Other read errors, including `401` and `403`, are evaluation errors.
- **Staleness is checked against the Application's latest operation.** The hook annotation is not enough: the syncing step treats a `Failed` operation as done once the Application is synced and healthy, so a sync that fails in its Sync phase after applying changes, or a selective sync (which runs no hooks), leaves the previous deploy's successful Job in place. The gate therefore reads the Application through the existing `ApplicationReader` port and judges the Job only when its `creationTimestamp` is at or after `status.operationState.startedAt`. A full sync always recreates a `BeforeHookCreation` hook after its operation starts, so a fresh Job is the latest sync's. An older Job is `pending` while the operation can still rerun it and `failed` once the operation ended `Failed` or `Error`; no current operation is `pending`, except as below. Both timestamps come from the cluster, and an unchanged pin keeps working because Argo CD starts no new operation for it.
- **A finished sync still counts after the branch moves.** Argo CD's latest operation is current while its revisions equal the Application's synced revisions, all sources included. A commit that changes nothing in the Application, or another source of it, moves the synced revisions without a new operation. The latest operation is then still the deployment's when all of this holds: it ended `Succeeded` or `Failed` with a finish time; the Application is `Synced`; for a source in the GitOps repository, the operation's revision is the pin commit or a later one, the synced revision is the same or later again, and the app's pin file is the same at all three (GitHub's comparison of the commits, renames included; a comparison with 300 files or more proves nothing); and every other source from that repository either meets the same condition or did not move. For a promoted app the deploy branch's revision must be the promotion commit itself. The Job must also have been created no later than the operation finished. Without that proof there is no current operation, as before. If GitHub cannot be reached for it, the gate waits as in a repository outage; another GitHub error is an evaluation error. The syncing step applies the same rule, so a failed sync ends the wait after the branch moved too, unless the Application is `OutOfSync` and so about to sync again.
- **A pin Argo CD reached without a sync fails as configuration.** The gate fails only when the Application is `Synced` with the after-phase deployment's own pin commit among its revisions, no operation is current or running, and the latest recorded operation (`status.operationState`, current or not) did not include the pin. Argo CD then reached the pin without syncing it, and the hook cannot run for this deploy: a missing or older Job fails at once with state `no_sync` and failure class `configuration`, which is not rolled back ([ADR 0017](0017-retry-before-rollback.md), decision 12). A later revision (another commit to a shared branch) whose latest operation is not the deployment's by the rule above stays `pending`; a deployment without a pin commit, and the staging phase, whose Application tracks a staging branch, are judged as before. The repository outage check comes first, so an outage never produces this verdict. A gate's `Evaluation` and stored result carry the class; the store accepts only `configuration` and only on a `failed` result, and the engine fails a deployment as `configuration` when every failed gate of the phase carries it, otherwise as `version`.
- **Logs are linked by a URL template** (`job.logs_url`, with `{app}`, `{namespace}`, `{job}`, `{uid}`, `{deployment}`, `{argocd_namespace}` and `{argocd_application}` replaced by path-escaped values, query-escaped after the first `?` or `#`, and no link while a placeholder has no value), stored as evidence `logs_url`. doorstep reads no pods or logs for it.
- **Skipped on rollbacks** (`SkipOnRollback`), with no per-gate opt-in.
- **RBAC is opt-in.** The kustomize component `components/job-gate` adds the ClusterRole `doorstep-jobs-reader` (`get` on `jobs` in `batch`) and its ClusterRoleBinding; the base is unchanged. A per-namespace RoleBinding is documented as the narrower alternative; for the staging phase the staging overlay renders that RoleBinding into each run's namespace (ADR 0027, decision 12). ADR 0001's reads gain "`get` on `batch/v1` Jobs, opt-in".

## Options considered

### A PostSync hook declared in git, read from the Job (chosen)

The Job spec is reviewed in git, Argo CD is the only applier and doorstep stays read-only. PostSync already means "after synced and healthy". Hook Jobs do not count towards Application health, so a failed validation cannot leave the Application `Degraded` and fail the rollback's health gate. No change to the pin writer or engine. Costs: `argocd.sync_timeout` must cover the Job's runtime, and users must keep a fixed name and the default delete policy.

### doorstep commits a uniquely named Job manifest per deployment

Still git-only, but needs multi-file atomic commits in both modes, template rendering, kustomization edits and pruning, and a second commit per deploy. A plain Job is immutable, shows the Application `Progressing` or `Degraded`, and a failed one stays in git and fails the rollback's health gate.

### An RBAC exception letting doorstep create Jobs

Breaks the "checkable in RBAC" property, gives doorstep cluster write credentials (creating a Job is effectively running any pod with that namespace's ServiceAccounts and Secrets), grows write methods in `internal/kube`, and Argo CD would see or prune an unmanaged Job.

### The verdict from the Application's `operationState` hook results

No new RBAC, but yields only a phase and message, is overwritten by the next operation, needs revision matching in shared GitOps repositories, and would change `internal/argocd`. The Job object gives counts, backoff limit and the terminal condition with its reason.

### A `creationTimestamp >= deployment.StartedAt` freshness guard

Falsely fails, and so rolls back, a deploy whose pin is unchanged (Argo CD rightly does not resync), and compares the Postgres clock with the Kubernetes clock. The operation start time has neither problem.

### The hook annotation as the only staleness defence

The first version of this decision. Review showed it can pass on old results: a `Failed` operation counts as done once synced and healthy, and a Sync-phase failure or selective sync runs no PostSync hook, leaving the previous `Complete` Job.

### Matching the Job against `operationState.syncResult.resources`

Would also catch the bypass, but the result is replaced by the next operation, needs a resource list instead of one timestamp, and catches nothing the timestamp misses.

### doorstep requests the missing sync

Patching the Application's `operation` would run the hook. RBAC cannot narrow `patch` on `applications.argoproj.io` to that field: the same grant rewrites `spec.source` and so deploys anything the AppProject allows, which breaks ADR 0001, decision 2, and ADR 0008's GET-only client. `resourceNames` narrows it per Application, not to the per-run staging Applications. An Argo CD API token whose Argo CD RBAC allows only `sync` is narrow, but adds a second credential, an Argo CD API client and the guards a write needs: only the deployment's own pin, once, recorded as a deployment event, only while no operation has started since the pin, and never during a repository outage, when the sync would error. The case is rare, an operator's sync resolves it, and failing without a rollback loses nothing.

### Documenting the limitation only

The gate would still wait for its timeout and then roll back and block a version whose only fault is that Argo CD had nothing to sync.

### "No current operation" alone

A multi-source Application whose operation synced the pin loses its current operation as soon as another source moves to a commit that renders no diff, so the gate would claim the hook never ran when it did. Checking the latest operation's own revisions for the pin avoids that. Only the latest operation is read, not `status.history`: the Job is replaced by every full sync, so it can only belong to the latest one.

### Ancestry alone to recognise the sync after the branch moved

An operation at a later commit than the pin contains the pin commit even when a commit in between reverted the pin or wrote a newer one, so a Job that validated another version would pass the gate. Comparing the pin file closes that. Reading the pinned digests at the operation's revision would prove the same with a second reader per pin format, and would have to know every image of the app.

### Pinning each deployment to the operation doorstep saw while syncing

Storing the operation's start time during the wait would need no GitHub calls, but a restart or a short operation between two reads would miss it, and the stored value still could not say which version a later commit deployed.

### Comparing the latest operation with the deployment's start

Puts the Postgres clock against the cluster's again, and an operation on a shared branch can start for another commit after the deployment starts without including the pin. Revision equality needs neither.

### The failure class in the gate's evidence

Needs no column, but evidence is free-form and external gates write their own, so any reporter could turn its failure into one that is not rolled back. A typed field is validated by the store.

### Reading Pods or pod logs for the link

A Kubernetes API log URL is not usable in a browser, reading `pods/log` widens RBAC, and copying logs into evidence risks mirroring secrets to GitHub. A template covers the Argo CD UI, Grafana with Loki and Kubernetes dashboards. Braces rather than `text/template` keep user input from executing template logic.

## Consequences

- `argocd.sync_timeout` must cover the rollout plus the Job's runtime, because the syncing step waits for the running hook. The gate's timeout covers only a missing, replaced or still running Job after the sync. doorstep cannot know a Job's runtime, so this is documented, not validated.
- The Job needs a fixed name and `BeforeHookCreation`, and must avoid `HookSucceeded` and short `ttlSecondsAfterFinished`; violations show as a pending gate with a message and then a timeout, never a silent pass. Retries belong to `backoffLimit`, since the first terminal failure is sticky.
- A sync that contains the hook stays `Running` while any resource is not `Healthy`, and Argo CD's auto-sync skips an Application with an operation in progress, so a rollback is not applied until the operation is terminated or Argo CD's `controller.sync.timeout.seconds` ends it; the docs recommend setting that above the largest `argocd.sync_timeout`.
- A failed PostSync hook fails the deploy only when the app has a `job` gate.
- The pin file is compared only once the branch has moved past the latest operation. While the operation is at the synced revision, a commit after the pin that replaced it, such as a hand-made rollback, is judged as this deployment's. The final check of the pin before a deployment succeeds catches that, except when the pin was restored before Argo CD synced the restoring commit.
- A deploy that changes only a hook, or nothing Argo CD renders, fails as `configuration` with the pin in place and no rollback. Syncing the Application by hand runs the Job, and deploying the same commit again then judges it. A new hook is best shipped with a change to a synced resource.
- `gate_results` gains a nullable `failure_class` column (migration 00030), compatible with the previous release.
- Without `logs_url` there is no logs link, so the docs recommend setting it. The API returns it as evidence and the web UI links it.
- Installs that do not use the gate grant nothing new. A cluster-wide `get` on Jobs can expose inline environment values in Job specs, so the namespaced RoleBinding is documented.
- No new modules, migration or store change.
- The gate reads the Application once per evaluation besides the Job, through the port `health` and `soak` already use; `gates.Application` carries the latest operation's start time.
- If `serve` does not register the type, `type: job` fails at startup with `unknown gate type`, never a silently passing gate.
