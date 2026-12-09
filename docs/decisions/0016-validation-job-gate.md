# 0016: The validation Job gate reads a PostSync hook

- Status: Accepted
- Date: 2026-12-09

## Context

Teams want to run their own validation after a deploy (smoke tests, API checks, browser tests) as a per-app Kubernetes Job, use its exit status as an after gate and link its logs. A failed validation should roll back like any failed gate.

[ADR 0001](0001-go-and-core-design.md), decision 2, makes git the only thing doorstep writes and Argo CD the only applier, checkable in the RBAC manifests. Running a Job seems to need a write. [ADR 0008](0008-kubernetes-rest-client.md) keeps `internal/kube` GET-only and records every new resource doorstep reads in an ADR.

Other constraints: the syncing step finishes only once the Application is synced to a revision containing the pin (for a promoted app, exactly its promotion commit or, for a rollback that wrote no commit, the head it found, [ADR 0025](0025-promoted-apps-deploy-through-forward-only-branches.md)) with no operation `Running`; the health gate fails an Application `Degraded` for a minute; gate state lives in evidence; evidence is shown in the UI and mirrored to GitHub; a rollback must be held back by nothing but Argo CD.

## Decision

- **The validation Job is a user-declared Argo CD PostSync hook.** The app's GitOps manifests contain a Job with a fixed `metadata.name` and `argocd.argoproj.io/hook: PostSync` (or Helm's `post-install`/`post-upgrade`, which Argo CD maps to PostSync). Argo CD creates it after every sync once synced resources are healthy, and with the default `BeforeHookCreation` delete policy replaces the previous run. doorstep writes no manifests and creates nothing.
- **doorstep reads the `batch/v1` Job with one `GET` per evaluation** (`/apis/batch/v1/namespaces/{ns}/jobs/{name}`) through `internal/jobs`, which imports only `internal/kube`. `internal/kube` has no write methods. `gates` owns the `JobReader` port and `gates.Job`; `cli` adapts them, and `gates.RegisterJobGate` registers the type separately from `RegisterBuiltins`.
- **Gate type `job`**, after and staging phases ([ADR 0027](0027-ephemeral-staging-before-the-prod-pin.md); in the staging phase a gate without `job.namespace` reads its Job in the run's staging namespace), metrics kind `job`, default timeout `10m`, configured with `job: {namespace, name, logs_url}`.
- **Verdict rules.** A Job that is not a PostSync hook fails at once. A Job that is not fresh (below) never passes. `Complete=True` on a fresh Job passes; `Failed=True` fails with the condition's reason and message. Not found, being deleted, stale, suspended or still active is `pending` until the timeout. While Argo CD cannot reach a repository the gate is `pending` whatever the Job shows, because the operation it is judged against may be an errored sync that ran no hooks ([ADR 0017](0017-retry-before-rollback.md), decision 4). Other read errors, including `401` and `403`, are evaluation errors.
- **Staleness is checked against the Application's latest operation.** The hook annotation is not enough: the syncing step treats a `Failed` operation as done once the Application is synced and healthy, so a sync that fails in its Sync phase after applying changes, or a selective sync (which runs no hooks), leaves the previous deploy's successful Job in place. The gate therefore reads the Application through the existing `ApplicationReader` port and judges the Job only when its `creationTimestamp` is at or after `status.operationState.startedAt`. A full sync always recreates a `BeforeHookCreation` hook after its operation starts, so a fresh Job is the latest sync's. An older Job is `pending` while the operation can still rerun it and `failed` once the operation ended `Failed` or `Error`; no operation at all is `pending`. Both timestamps come from the cluster, and an unchanged pin keeps working because Argo CD starts no new operation for it.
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

### Reading Pods or pod logs for the link

A Kubernetes API log URL is not usable in a browser, reading `pods/log` widens RBAC, and copying logs into evidence risks mirroring secrets to GitHub. A template covers the Argo CD UI, Grafana with Loki and Kubernetes dashboards. Braces rather than `text/template` keep user input from executing template logic.

## Consequences

- `argocd.sync_timeout` must cover the rollout plus the Job's runtime, because the syncing step waits for the running hook. The gate's timeout covers only a missing, replaced or still running Job after the sync. doorstep cannot know a Job's runtime, so this is documented, not validated.
- The Job needs a fixed name and `BeforeHookCreation`, and must avoid `HookSucceeded` and short `ttlSecondsAfterFinished`; violations show as a pending gate with a message and then a timeout, never a silent pass. Retries belong to `backoffLimit`, since the first terminal failure is sticky.
- A failed PostSync hook fails the deploy only when the app has a `job` gate.
- Without `logs_url` there is no logs link, so the docs recommend setting it. The API returns it as evidence and the web UI links it.
- Installs that do not use the gate grant nothing new. A cluster-wide `get` on Jobs can expose inline environment values in Job specs, so the namespaced RoleBinding is documented.
- No new modules, migration or store change.
- The gate reads the Application once per evaluation besides the Job, through the port `health` and `soak` already use; `gates.Application` carries the latest operation's start time.
- If `serve` does not register the type, `type: job` fails at startup with `unknown gate type`, never a silently passing gate.
