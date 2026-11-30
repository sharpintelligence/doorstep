# Argo CD

After a pin lands, doorstep waits for Argo CD to roll it out. It never syncs, refreshes, patches or annotates Applications and holds no Argo CD token: it only reads the `Application` resource through the Kubernetes API (`get` and `watch` on `applications.argoproj.io`). See [ADR 0008](decisions/0008-kubernetes-rest-client.md).

Each app names one Application: `apps[].argocd.application` (default: the app name) in `apps[].argocd.namespace` (default `argocd`).

## When a deploy counts as synced

All of these must hold at once:

1. the synced revision contains the pin commit (below);
2. `status.sync.status` is `Synced`;
3. no sync operation is `Running` or `Terminating`;
4. `status.health.status` is `Healthy`;
5. health was assessed no earlier than the sync operation finished (otherwise the reason is `progressing`).

This is `argocd app wait --sync --health --operation` plus the last check. The `syncing` state covers the whole rollout; the `health` after-gate then normally passes at once.

An operation that ended `Failed` does not fail the deploy if the resources still ended `Synced` and `Healthy`.

### Contains the pin

Several apps often share a GitOps repository, so by the time Argo CD refreshes, the head may be another app's later commit. doorstep accepts any synced revision that contains the pin: equal, or a descendant according to GitHub's compare API (`ahead` or `identical`). Each revision costs one GitHub call per wait. A GitHub error counts as "not yet". A `404` (the Application tracks another repository or a fork) is logged at `warn` and counts as "not contained", which shows up as a timeout with reason `not_observed`.

`doorstep argocd status` without the GitHub App only accepts an equal revision.

### Multi-source Applications

For `spec.sources`, the candidates are the `status.sync.revisions` entries whose `repoURL` is the app's GitOps repository (`https://github.com/owner/name`, `git@github.com:owner/name` or `ssh://git@github.com/owner/name`, case-insensitive, `.git` optional, host ignored). If none matches, every 40-hex revision is a candidate. Chart versions are never sent to GitHub. If Argo CD reports revisions but none is a commit (for example a Helm chart source), the reason is `untracked_revision`. The recorded revision is the list joined with `, `.

## Timeouts

`apps[].argocd.sync_timeout` (default `10m`) bounds each wait. On expiry the deploy gets `core.ErrSyncTimeout` with the last reason, for example `argocd: sync timed out after 10m0s: application health is degraded: Deployment web: Deployment exceeded its progress deadline`. If the Application could not be read at all, the reason is `unavailable`. A shutdown is never reported as a timeout; after a restart the engine resumes the wait with the remaining time ([engine.md](engine.md#resuming-a-sync-wait)). A [retry](engine.md#retry-before-rollback) starts a new window.

The `health` gate has its own `timeout` (default `10m`), which only matters if health is lost again after syncing.

**With a [`job` gate](gates.md#job)**, the validation Job is a PostSync hook, and Argo CD keeps the operation `Running` until it finishes, so `sync_timeout` must cover the rollout plus the Job. A failed hook ends the operation `Failed`; the `job` gate then fails the deploy with the Job's reason. Without a `job` gate, a failed PostSync hook does not fail the deploy.

Argo CD notices new commits by polling (about every 3 minutes) unless its [GitHub webhook](https://argo-cd.readthedocs.io/en/stable/operator-manual/webhook/) is configured. Configure it for fast deploys and keep `sync_timeout` well above the polling interval. An Application without automated sync waits for someone to sync it; raise `sync_timeout` if people do that by hand.

## Failing before the timeout

Only deterministic conditions end a wait early:

| Condition | Error |
| --- | --- |
| The Application does not exist, is deleted, or none is configured | `core.ErrSyncTargetNotFound` |
| The Kubernetes API answers `401` or `403` | `core.ErrSyncForbidden` |
| The current sync operation `Failed` on a revision that contains the pin | `core.ErrSyncFailed` |

Everything else waits until the timeout: operation phase `Error` (Argo CD retries it), `Degraded` (often flaps during a rollout), `Missing`, `Suspended`, `OutOfSync`, `untracked_revision` and API errors. A sync that fails before writing a `syncResult` (for example a manifest generation error) still fails fast, matched by its requested revision.

## Failure reasons

Each non-ready status carries a stable reason and a class hint. The [retry policy](engine.md#classification) refines the class with pod signals and history and decides whether to retry. Reasons are chosen in table order.

| Reason | When | Class |
| --- | --- | --- |
| `sync_failed` | the current sync operation failed | `version` for a failed sync hook; `configuration` for `... is invalid: ...`; else `unknown` |
| `untracked_revision` | no candidate revision is a Git commit | `configuration` |
| `not_observed` | Argo CD has not reached a revision containing the pin | `transient` |
| `sync_error` | operation phase `Error`, or a `ComparisonError`, `SyncError` or `InvalidSpecError` condition | `transient` |
| `sync_running` | a sync is still running | `unknown` |
| `out_of_sync` | `OutOfSync` | `configuration` without automated sync, else `unknown` |
| `degraded` | health `Degraded` | `version` |
| `missing` | health `Missing` | `unknown` |
| `suspended` | health `Suspended` | `unknown` |
| `progressing` | health `Progressing`, unknown, or read before the operation finished | `unknown` |
| `not_found` | no Application | `configuration` |
| `forbidden` | the API refused the read | `configuration` |
| `unavailable` | the API could not be read until the timeout | `transient` |

Up to 20 failing, unhealthy or out-of-sync resources are listed with each failure. Argo CD 3 does not store per-resource health by default, so it may show as `unknown`.

## How waiting works

No informer or cache. Each wait does a `GET`, then a watch on the Application (30 s server timeout), and repeats. Failed reads back off from 1 s to 30 s, so a broken watch degrades to a `GET` every 30 s. One wait holds at most one connection; at most one wait runs per app.

## Connecting to the cluster

`serve` builds the client whenever apps are configured and refuses to start if it cannot (unreadable kubeconfig, or no ServiceAccount outside a cluster). It reads nothing until a deployment syncs or a gate reads an Application.

| Key | Flag | Environment variable | Default |
| --- | --- | --- | --- |
| `kubernetes.kubeconfig` | `--kubeconfig` (`serve`, `argocd status`) | `DOORSTEP_KUBECONFIG` | empty: in-cluster |
| `kubernetes.context` | `--kube-context` (`serve`, `argocd status`) | `DOORSTEP_KUBE_CONTEXT` | the kubeconfig's `current-context` |

### In the cluster

Without a kubeconfig doorstep uses the pod's ServiceAccount: `KUBERNETES_SERVICE_HOST`/`PORT`, the mounted CA bundle as the only trust root, and the mounted token, re-read on every request so bound-token rotation needs no restart. The [install base](install.md) grants the RBAC.

### With a kubeconfig

doorstep never falls back to `$KUBECONFIG` or `~/.kube/config`; a kubeconfig is used only when named. A context needs a kubeconfig. Supported (enough for kind, k3s, k3d, Talos, minikube and MicroK8s):

- `server` (`https`, or `http` only to loopback), `certificate-authority[-data]`, `tls-server-name`;
- `token` or `tokenFile` (re-read per request);
- `client-certificate[-data]` with `client-key[-data]`.

Relative paths resolve against the kubeconfig's directory. Refused with `kube.ErrUnsupportedAuth`: `exec` plugins, `auth-provider`, `username`/`password`, impersonation, `insecure-skip-tls-verify` and `proxy-url`. For EKS, GKE, AKS or anything needing a plugin, run `kubectl proxy` and point a kubeconfig at it:

```yaml
apiVersion: v1
kind: Config
current-context: proxy
clusters:
  - name: proxy
    cluster:
      server: http://127.0.0.1:8001
contexts:
  - name: proxy
    context:
      cluster: proxy
users: []
```

Credentials go only to the configured API server; redirects and environment proxies are refused; TLS 1.2 minimum. A `GET` times out after 30 s and reads at most 16 MiB.

## `doorstep argocd status`

```sh
doorstep argocd status <app> --config config.yaml [--kubeconfig PATH] [--kube-context NAME] [--revision SHA]
```

Reads the app's Application with the same connection and permissions as `serve`. Use it after installing to check RBAC and connectivity.

```text
application  argocd/blog
sync         synced
revision     0123456789abcdef0123456789abcdef01234567
operation    Succeeded: successfully synced (all tasks run)
health       degraded: one pod failing
resources
  apps/Deployment blog/web: degraded, Synced: Deployment exceeded its progress deadline
```

`--revision` adds `pin`, `reached`, `ready` and the failure `reason` and class. The command exits non-zero only when the Application cannot be read, not when it is unhealthy.

## Troubleshooting

| Symptom | Cause |
| --- | --- |
| `not running in a kubernetes pod ... set DOORSTEP_KUBECONFIG or pass --kubeconfig` | outside a cluster without a kubeconfig |
| `kube api: 403 Forbidden` | the ServiceAccount lacks `get` on `applications.argoproj.io` in that namespace ([install.md](install.md#rbac)) |
| `sync target not found` | `argocd.application` or `argocd.namespace` is wrong |
| `unsupported kubeconfig setting` | exec, auth-provider, basic auth, impersonation, `insecure-skip-tls-verify` or `proxy-url`; use `kubectl proxy` |
| timeouts with reason `not_observed` | Argo CD has not refreshed (configure its webhook), tracks another branch or path, or the App cannot read the GitOps repository; a `github compare found no such commit` warning means it tracks another repository |
| reason `untracked_revision` | the source is a Helm chart or other non-Git source; point `gitops.repo` at the repository the Application syncs |
| `out_of_sync` with class `configuration` | automated sync is off; sync by hand or enable it |
| `syncing → syncing` events and `deploy.retrying` | the deploy was not healthy in time and doorstep is retrying the same pin; the event's `diagnosis` says why ([engine.md](engine.md#retry-before-rollback)) |
