# Deployment engine

The engine (`internal/engine`) drives one deployment through its states. It does not decide what to deploy (intake, the API and rollback requests queue deployments), and every effect goes through a port filled by an adapter in `internal/cli` ([architecture.md](architecture.md#engine-ports)). Decision record: [ADR 0012](decisions/0012-deployment-engine.md).

```
     queued ──── admit ────► resolving ── resolve ──► pinning ── pin ──► syncing ── sync ──► verifying ── verify ──► succeeded
       │ before gates          │ registry, blocks      │ gitops          │ argocd  ▲ retry    │ after gates
       │ pending: release 30s  │ not pushed: 15s       │                 │         └ same pin │ pending: release 10s
       ▼                       ▼                       ▼                 ▼                    ▼
     failed                  failed                  failed            failed               failed
```

## Running

`serve` runs one queue runner per replica with the engine as its handler whenever at least one app is configured (otherwise it logs `engine idle: no apps configured`). The queue guarantees one worker and one active deployment per target ([queue.md](queue.md#runner)).

- Each replica handles at most `engine.concurrency` claims at once (`DOORSTEP_ENGINE_CONCURRENCY`, default 4, [configuration.md](configuration.md#engine)).
- A claim holds a slot while its step runs: the pin step while a pull request waits to merge, the sync step while Argo CD syncs (up to `argocd.sync_timeout` per attempt). With the default, a fifth app ready to deploy waits while four are syncing on that replica. Raise the setting or add replicas if many apps deploy at once.
- Waiting on before gates, pending after gates or a retry backoff releases the claim and takes no slot.
- With apps configured, `serve` refuses to start without a GitHub App (to pin) and a Kubernetes connection (to read Argo CD; in-cluster or `--kubeconfig`/`--kube-context`).

## Steps

Each claim runs steps until the deployment is terminal, a step asks to be released, or an error stops it. Every step works from the persisted deployment, so a re-claim after a crash resumes at the current state.

| State | Step | Not yet | Fails when |
| --- | --- | --- | --- |
| `queued` | evaluate the `before` gates; on pass the deploy *starts* (`deploy.started`) | gates pending: retry in 30 s | the app is no longer configured; a gate failed |
| `resolving` | deploys: resolve `image:<commit-sha>` to a digest and refuse a [blocked](rollback.md#blocks) digest; rollbacks: use the preset digest | image not pushed (`404`) or denied (`401`/`403`): retry in 15 s | invalid reference; digest blocked; no image within 15 minutes |
| `pinning` | write the pin with any pending [block trailers](rollback.md#blocks-in-git) | | refused by the GitOps repository; other errors (including an unmerged pull request) past 45 minutes |
| `syncing` | wait until Argo CD synced a revision containing the pin commit and the Application is healthy | a transient failure may be [retried](#retry-before-rollback) on the same pin | sync failed or timed out, Application not found or forbidden, and no retry |
| `verifying` | evaluate the `after` gates; then [confirm the pin](#confirming-the-pin) | gates pending: retry in 10 s | a gate failed; the pin no longer holds the digest |

### Before gates hold the deployment in `queued`

A `schedule` or `lock` gate can hold a deploy for days. The deployment stays `queued` (not `resolving`) and is released every 30 seconds, so rollbacks and urgent deploys of the target still outrank it, and each re-claim batches again: the newest commit wins when the window opens. A failed before gate fails the deployment straight from `queued`.

### Error classification and deadlines

| Error | Examples | Effect |
| --- | --- | --- |
| permanent | invalid image reference; pin not found or ambiguous; unsupported YAML; protected branch; pin overwritten; pull request closed; file too large; app without a GitOps target | fails the deployment at once |
| needs attention | the pin pull request was tampered with | fails at once and leaves the pull request open for a person |
| image not ready | registry `404`, `401`/`403` | retry every 15 s until the resolve deadline |
| Argo CD wait failure | sync failed, timed out, Application not found or forbidden | asks the failure policy, which may [retry](#retry-before-rollback) |
| state conflict | someone else (a cancel, a rollback, another worker) changed the deployment | stops quietly |
| context cancelled | shutdown or lost lease | stops; the entry is released for another worker |
| anything else | network errors, `5xx`, rate limits, pull request merge timeout | retry with backoff (5 s doubling to 5 minutes) until the deadline |

Deadlines are measured from when the deployment entered its state, on the database clock:

| State | Deadline |
| --- | --- |
| `queued` | the gates' own [timeouts](gates.md#timeouts) |
| `resolving` | 15 minutes |
| `pinning` | 45 minutes (longer than the 30 minute pull request merge timeout); a pull request still open at the deadline fails the deployment and is closed |
| `syncing` | `argocd.sync_timeout` (default 10 minutes) per attempt, from the end of any retry pause |
| `verifying` | pending gates: their own timeouts. Reading or re-pinning the pin: 1 hour |

Past its deadline the deployment fails with the last error as its reason and class `transient`.

### Resuming a sync wait

After a restart the engine resumes a sync wait with only the remaining time (at least 10 seconds). When it runs out, the engine reads the Application once more: synced and healthy moves on, anything else fails as a sync timeout with the reason from that read (out of sync, degraded, progressing).

If the pin was already current (set by hand, or the value was already in git), there is no pin commit to wait for: the engine waits for the Application to be `Healthy` within the sync timeout and notes `pin already current; no pin commit to wait for`.

### Confirming the pin

Argo CD cannot tell a running deploy from a reverted one: a revert commit descends from the pin commit. Before a deploy succeeds, the engine reads the pin on the GitOps branch. If it no longer holds the deployment's digest (reverted or replaced outside doorstep, for example through the [self-hosting escape hatch](self-hosting.md#escape-hatch)), the deployment fails with class `unknown`: `the GitOps repository no longer pins <digest> (it pins <current>)`. That failure is not eligible for automatic rollback, and a failed deployment is never a rollback target. If the pin file is gone the deployment fails with class `configuration`; other read errors are retried for up to an hour.

### Rollbacks

A [rollback](rollback.md) goes through the same states, but skips resolving and the block check and pins its preset digest. Most gates are [skipped for rollbacks](gates.md#rollbacks); `health` still runs.

Before succeeding, the engine pins the rollback's digest again. If it is still pinned nothing is written and the rollback succeeds. If not (a cancelled deploy landed its pin late, see [the late-pin race](rollback.md#the-late-pin-race)), the engine writes it again, waits for Argo CD to sync the new commit and re-runs the `after` gates, all within the 1 hour verify deadline. Past the deadline the rollback fails with class `transient`.

### Failure policy

Every failure goes through the failure policy, which returns a decision:

| Field | Values |
| --- | --- |
| action | `fail` or `retry` |
| reason | `transient`, `version_caused`, `retries_exhausted`, `not_retryable`, `retries_disabled`, `newer_release_queued` |
| class | `transient`, `version`, `configuration`, `unknown` |
| summary | one line, such as `transient: image pull failing on node pi-3` |

The policy only judges; it never rolls back. Only Argo CD wait failures in `syncing` can be retried. A deploy that failed while `pinning` closes its pull request, unless it needs attention. The failure reason is one line of at most 500 characters. The `failed` event carries:

```json
{
  "stage": "syncing",
  "failure_class": "transient",
  "sync_reason": "degraded",
  "attempts": 3,
  "decision": "retries_exhausted",
  "rollback_eligible": true,
  "diagnosis": {"verdict": "transient", "summary": "transient: image pull failing on node pi-3", "...": "..."},
  "auto_rollback": {"outcome": "queued", "rollback_id": 43, "to_deployment_id": 41, "digest": "sha256:1111aaaa2222..."}
}
```

Its message is `failed while <stage>`, plus `after N attempts` when there was more than one. **`rollback_eligible`** is true for a deploy (never a rollback) that failed in `syncing` or `verifying` after pinning, when the decision is `version_caused` or `retries_exhausted`, or an after gate failed with class `version`. Configuration failures and `newer_release_queued` are never eligible. Manual rollback is always available.

### Automatic rollback

For an eligible failure of an app with `auto_rollback: true` ([configuration.md](configuration.md#apps)), failing the deploy, queuing the rollback, blocking the version and auditing happen in one transaction ([rollback.md](rollback.md#automatic-rollbacks)), so there is never a rollback without a failed deploy or the reverse. The trigger is `gate_failed` (failure in `verifying`) or `sync_failed` (in `syncing`).

| Outcome | Meaning | Appended to the event message and `deploy.failed` |
| --- | --- | --- |
| `queued` | rollback queued, version blocked | `rolling back automatically to sha256:1111aaaa2222 (deployment 41) as deployment 43` |
| `withheld_migrations` | nothing queued or blocked | `automatic rollback withheld: release contains database migrations (deployment 44); roll back with --confirm-migration-rollback` |
| `no_target` | no earlier successful, unblocked deployment | `automatic rollback not possible: no earlier successful deployment` |
| `same_version` | the failing digest is the last one that succeeded | `automatic rollback skipped: this digest is the last one that succeeded` |
| `rollback_in_progress` | a rollback is already queued or running | `automatic rollback skipped: a rollback is already in progress` |

For `withheld_migrations` the failure reason also gets `; automatic rollback withheld: release contains database migrations; roll back with --confirm-migration-rollback`. If someone cancelled or rolled back the deploy by hand meanwhile, the engine stops quietly. If the rollback service rejects the request, the error is logged and the deploy fails without an automatic rollback. A database error undoes everything and the next claim reaches the same decision.

## Retry before rollback

Small or old hardware fails deploys for reasons unrelated to the new version: a slow node, an image pull timeout, an OOM kill, a node that drops. doorstep waits long enough to tell those apart from a bad version ([ADR 0017](decisions/0017-retry-before-rollback.md)).

A retry is a fresh observation window on the same pin: no write to git or the cluster.

1. The sync step fails. The policy decides `retry` or `fail`.
2. On `retry`, the engine records `attempt N failed; retrying (attempt N+1 of M) in <delay>`, counts `doorstep_deployment_retries_total`, sends `deploy.retrying` on the first retry only, and releases the claim for the delay. The next attempt gets the full `argocd.sync_timeout` again.
3. On `fail`, `deploy.failed` says why: `<summary>; not retried` (version-caused), `still failing after N attempts: <summary>`, `not retried because a newer deployment is waiting: ...` or `not retried because retries are disabled: ...`.
4. Success after a retry says `succeeded on attempt N of M`.

Retries apply to deploys and rollbacks. Failures in `queued`, `resolving` and `pinning` use the deadlines above, and after-gate failures are final: gates have their own patience.

### What a retry cannot fix

A retry is passive: doorstep waits again, but nothing on the cluster changes because of it. It helps while the cluster converges on its own (an image pull Kubernetes retries, a pod waiting for capacity, a node coming back, a slow start). It does not help when:

- **A crash-looping or not-ready pod stays on its node.** Kubernetes restarts it in place; it does not reschedule it.
- **A failed sync is not re-run.** Argo CD does not retry a failed sync operation unless the Application sets `syncPolicy.retry` or someone syncs by hand.

doorstep never writes to the cluster ([ADR 0001](decisions/0001-go-and-core-design.md)), so it cannot sync or delete pods itself. Set `syncPolicy.retry` on the Application if failed syncs should be retried, and lower `retry.max_attempts` for apps where waiting cannot help.

### Backoff and the worst case

Per app, `retry: {enabled, max_attempts, backoff, max_backoff}` ([configuration.md](configuration.md#apps)) defaults to on, 3 attempts, 1 minute doubling, capped at 10 minutes. With a 10 minute sync timeout, a deploy that never becomes healthy fails after 3 × 10m + 1m + 2m = 33 minutes instead of 10. Each attempt holds an `engine.concurrency` slot, so many apps retrying at once can delay other deploys.

If another deployment of the target is waiting (a fix forward, an urgent deploy), the policy fails with `newer_release_queued` instead of retrying.

### Classification

Every failure gets a diagnosis, even with retries disabled. Rules, in order:

| Rule | Verdict |
| --- | --- |
| not an Argo CD wait failure in `syncing` | the engine's class, not retried |
| `not_found`, `forbidden`, `untracked_revision`, or `out_of_sync` with manual sync | `configuration`, not retried |
| `sync_failed` with a sync hook `Failed` or `Error` (such as a failing migration Job) | `version`, not retried |
| `sync_failed` with an object rejected as invalid | `configuration`, not retried |
| a new-version pod waiting with `InvalidImageName` or `RunContainerError` | `version` |
| unschedulable pods, `ErrImagePull`/`ImagePullBackOff`, a lost node, `Evicted`, containers stuck creating, or running but not ready without restarts | `transient` |
| `CrashLoopBackOff` or `OOMKilled` | [by evidence](#evidence-the-hardware-or-the-release) |
| no signal, `degraded` | `unknown` |
| no signal, other reason | the reason's class |

`transient` and `unknown` are retried while attempts remain, then fail with `retries_exhausted`; `version` fails at once with `version_caused`. Signals come from pods when [pod diagnostics](#pod-diagnostics) are on, otherwise from the Argo CD failure message and the messages of unhealthy workloads (Pods, Deployments, StatefulSets, DaemonSets, ReplicaSets, Argo Rollouts).

### Evidence: the hardware or the release

For a crash loop or OOM kill, in order:

1. A pod of the previous digest is also not ready on the same node: `transient` (hardware).
2. The same termination reason and exit code on two or more nodes, in this or an earlier attempt: `version`.
3. Another digest of this target crashed on the same node in the last 7 days, in a diagnosis that was not `version`: `transient`.
4. A pod of the previous digest is ready on the same node: `version`.
5. Otherwise `unknown`, which is retried.

On a single-node homelab, rule 3 can blame the hardware for a version that broke twice in a week; the attempt budget bounds the cost.

### Pod diagnostics

Argo CD's Application does not list pods, so node-level evidence needs pod reads. They are opt-in: `kubernetes.pod_diagnostics: true` (`DOORSTEP_KUBE_POD_DIAGNOSTICS`), plus a RoleBinding per namespace to the ClusterRole from `components/pod-diagnostics`, or `components/pod-diagnostics-cluster-wide` ([install.md](install.md#pod-diagnostics)).

On a failure doorstep lists pods in the namespaces of the Application's workloads (at most five namespaces and 200 pods, 15 seconds per lookup). Only node, images, phase, reason, conditions and container states are read; environment values never are. A `403` or other error is logged at `warn` and classification falls back to the Application.

## Pins of stopped deployments

A cancelled or superseded deployment that had started pinning has its pull request closed and branch deleted (a no-op in commit mode), as does a deployment that failed while `pinning`, unless it needs attention.

## Notifications and metrics

The worker that performs a transition announces it, so at most one replica does. Delivery is at most once: a crash right after a transition loses the notification and metric ([ADR 0006](decisions/0006-notifications-are-best-effort.md), [notifications.md](notifications.md#delivery)).

| Event | When | Metric |
| --- | --- | --- |
| `deploy.queued` | after the enqueue commits (intake, rollbacks, manual deploys); not repeated for a duplicate request | |
| `deploy.started` | `queued → resolving` | `doorstep_deployments_started_total` |
| `deploy.retrying` | first retry only | `doorstep_deployment_retries_total` on every retry |
| `deploy.succeeded`, `deploy.rolled_back` | `verifying → succeeded` | duration, outcome `succeeded` or `rolled_back` |
| `deploy.failed` | `→ failed`, with the decision and any [automatic rollback](#automatic-rollback) outcome | duration, outcome `failed` or `rollback_failed` |
| `deploy.superseded` | by the claim that superseded it | duration, outcome `superseded` |
| `deploy.cancelled` | after a rollback request or manual cancel | duration, outcome `cancelled` |

Because `deploy.queued` is sent after the commit, a deployment claimed at once can report `deploy.started` first. Durations run from `started_at` to `finished_at`, zero if never started.
