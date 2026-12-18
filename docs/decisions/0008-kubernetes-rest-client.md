# 0008: A small Kubernetes REST client, one get and watch per wait

- Status: Accepted
- Date: 2026-12-06

## Context

After a pin lands, doorstep waits until the Argo CD `Application` is synced to a revision containing it (for an image app; [ADR 0025](0025-promoted-apps-deploy-through-forward-only-branches.md) records the promoted-app rule) and healthy. ADR 0001 rules out the Argo CD API; doorstep reads `Application` resources through the Kubernetes API. The first architecture plan used the client-go dynamic client with an informer.

The need is narrow: read one named Application in one namespace and be told when it changes, at most one wait per app at a time. It needs in-cluster ServiceAccount auth in production and a kubeconfig in development, with the same posture as the GitHub client: credentials only to the configured host, no redirects, bounded reads, rotated credentials picked up without a restart.

## Decision

- `internal/kube` is a small typed REST client on `net/http` with no `k8s.io` dependency. It connects with the in-cluster ServiceAccount (`KUBERNETES_SERVICE_HOST`/`PORT`, CA bundle, token file re-read on every request) or an explicitly named kubeconfig, supporting server, CA, token or token file and client certificate. Exec and auth-provider plugins, basic auth, impersonation, `insecure-skip-tls-verify` and `proxy-url` are refused; `kubectl proxy` is the escape hatch. There is no implicit fallback to `$KUBECONFIG` or `~/.kube/config`.
- Credentials are sent only when scheme and host match the configured API server; redirects are refused. A given CA bundle is the only trust root. `GET`, `POST` and `DELETE` response bodies are capped at 16 MiB, watch streams at 64 MiB, error messages at 512 bytes.
- `internal/argocd` decodes only the Application fields it uses. No informer, cache or background goroutine: each wait does a `GET`, then a `WATCH` filtered by `metadata.name` from the returned `resourceVersion`, with a server-side timeout equal to the resync interval (30 s). Any watch problem (end of stream, `410 Gone`, decode or transport error) falls back to a fresh `GET`, so the watch degrades to polling.
- doorstep reads Argo CD Applications (this ADR), validation Jobs ([0016](0016-validation-job-gate.md)) and, when enabled, pods ([0017](0017-retry-before-rollback.md)), all through this client. With a `backup` gate that names a CronJob or CloudNativePG cluster it also reads those and creates Jobs or Backups, the client's only `POST`; a `409 AlreadyExists` is reported as its own sentinel so creates can be retried under a fixed name. Pruning older CloudNativePG Backups doorstep created is the client's only `DELETE`, sent with a UID precondition and `propagationPolicy: Orphan` ([0015](0015-migration-aware-releases.md)).

## Options considered

### Small REST client, get and watch per wait (chosen)

A few hundred lines, in the style of the hand-written `internal/github`. Nothing is held between waits, there is no `Start`/`HasSynced` lifecycle to wire, it works unchanged when RBAC is narrowed to one namespace, and an RBAC error surfaces on the call that hit it. Cost: owning the kubeconfig subset and the watch loop, and no direct credential plugin support.

### client-go dynamic client with an informer

Standard and supports every kubeconfig, but brings `k8s.io/client-go`, `apimachinery`, `api` and their protobuf and OpenAPI dependencies into the binary and the vulnerability scan for one get and one watch. A cluster-wide informer caches every Application with its status, needs list permission across namespaces and a start/sync lifecycle. Exec plugins only matter on development machines, where `kubectl proxy` covers them.

### client-go typed `Get` and `Watch` without an informer

Smaller, but the same dependency graph, and doorstep would still decode into `unstructured` maps.

### Polling only

Simplest, but every wait adds up to one interval of latency after Argo CD reports healthy, or polls the API server often. The watch is prompt, and the polling fallback keeps the same code correct when it fails.

## Consequences

- No new modules.
- Development against clusters with exec-based auth goes through `kubectl proxy`.
- Engine code sees only `core` types (`core.SyncStatus`, `core.Health`, `core.SyncFailure`) and sentinels, never Kubernetes or Argo CD types.
