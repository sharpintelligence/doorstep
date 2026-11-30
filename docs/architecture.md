# Architecture

The current map of doorstep: what it does, how a deployment flows, how the packages depend on each other and what it builds on. The [ADRs](decisions/README.md) explain why.

## Purpose and scope

doorstep sits upstream of [Argo CD](https://argo-cd.readthedocs.io/) and decides what gets deployed and when. It:

- accepts deploy requests from GitHub webhooks, polling, its HTTP API, web UI and CLI;
- queues them, one active deployment per app and environment, honouring freeze locks;
- resolves image tags to digests and commits the digest to the GitOps repository;
- waits for Argo CD to sync and report healthy, evaluates gates and rolls back by re-pinning the previous digest;
- notifies people and records every transition.

Git is the only thing doorstep writes. Argo CD stays the only thing that applies manifests. doorstep reads Argo CD `Application` resources, plus validation Jobs when the `job` gate is used ([ADR 0016](decisions/0016-validation-job-gate.md)) and pods when pod diagnostics are on ([ADR 0017](decisions/0017-retry-before-rollback.md)).

```mermaid
flowchart LR
    people["People: web UI, API, CLI"] --> doorstep
    github["GitHub App"] -->|webhooks| doorstep
    doorstep((doorstep))
    doorstep -->|read: checks, commits, branch heads| github
    doorstep -->|read: tag to digest| registry["OCI registry"]
    doorstep -->|read and write: state| postgres[("Postgres")]
    doorstep ==>|only write: pin commits and pull requests| gitops["GitOps repository"]
    doorstep -->|read: Applications, Jobs, pods| kube["Kubernetes API"]
    doorstep -->|read: gate queries| prom["Prometheus"]
    doorstep -->|notify, commit statuses| out["Slack, webhooks, GitHub"]
    gitops -.->|synced by| argo["Argo CD"]
    argo -.-> kube
```

## Deployment flow

```mermaid
flowchart TD
    intake["Intake: webhook, poll, API, CLI"] --> queue["Queue + lock: one active deployment per app and environment, freeze locks"]
    queue --> before["Before gates: checks, lock, schedule, external, backup webhook for migrations"]
    before -->|fail| failed
    before -->|pass| resolve["Registry: resolve tag to digest"]
    resolve --> pin["GitOps: commit pin via GitHub API"]
    pin --> sync["Argo CD: wait until the Application is synced to the revision"]
    sync -->|not healthy in time: classify| retry{"Transient or unknown, budget left?"}
    retry -->|yes: wait with backoff| sync
    retry -->|no| failed
    sync -->|synced and healthy| after["After gates: health, soak, prometheus, validation Job, external"]
    after -->|pass| succeeded(["Succeeded"])
    after -->|fail| failed(["Failed"])
    failed -->|auto_rollback| migration{"Crossed a flagged migration?"}
    migration -->|no| rollback["Rollback queued at high priority: re-pins the previous digest through the same path"]
    migration -->|yes| withheld(["Rollback withheld: a person decides"])
```

Every transition is recorded in history, every gate result is mirrored to a GitHub commit status, and [notifications](notifications.md) report queued, started, retrying, terminal and lock events.

## Package map

One binary, `cmd/doorstep`; everything else is under `internal/`, so there is no public Go API. Install manifests are in `deploy/kustomize` ([install.md](install.md)).

| Package | Responsibility |
| --- | --- |
| `cmd/doorstep` | `main`: wires signals, args, stdio and environment into `cli.Run`; embeds `time/tzdata` |
| `internal/cli` | cobra commands. `serve` is the composition root and holds the adapters between packages (`engine.go`, `apps.go`, `gates.go`, `intake.go`, `retry.go`, `jobs.go`, `deploys.go`, `web.go`, `locknotify.go`). The other commands call the API or the database |
| `internal/config` | configuration model, defaults, environment overrides, validation, secret references |
| `internal/core` | domain types, the state machine (`State.CanTransitionTo`) and shared errors; imports nothing internal |
| `internal/engine` | the deployment state machine: runs admit, resolve, pin, sync and verify as idempotent, resumable steps and declares the ports it uses ([engine.md](engine.md)) |
| `internal/store` | Postgres: migrations, transactions, deployments, history, queue claims, locks, blocks, tokens, sessions, audit log ([database.md](database.md)) |
| `internal/queue` | queue adapter and the `Runner` worker loop: claims, wake-ups, polling, heartbeats ([queue.md](queue.md)) |
| `internal/locks` | freeze locks, their audit rows, expiry and reminder sweep ([locks.md](locks.md)) |
| `internal/intake` | merge and CI detection, the GitHub webhook handler and the poller ([below](#merge-and-ci-detection)) |
| `internal/registry` | tag to digest resolution ([below](#registry-resolution)) |
| `internal/gitops` | the pin writer ([gitops.md](gitops.md)) |
| `internal/argocd` | read-only `Application` watcher ([argocd.md](argocd.md)) |
| `internal/kube` | small Kubernetes REST client ([ADR 0008](decisions/0008-kubernetes-rest-client.md)) |
| `internal/pods` | opt-in pod lister for retry diagnostics |
| `internal/jobs` | `batch/v1` Job reader for the `job` gate |
| `internal/retry` | the retry-before-rollback failure policy ([engine.md](engine.md#retry-before-rollback)) |
| `internal/gates` | gate types, per-app plans and the evaluator ([gates.md](gates.md)) |
| `internal/promquery` | Prometheus HTTP API client for the `prometheus` gate ([ADR 0013](decisions/0013-prometheus-query-gate.md)) |
| `internal/windows` | cron-based deploy windows for `schedule` gates |
| `internal/pathglob` | path patterns for `source.ignore_paths` |
| `internal/rollback` | rollback requests, automatic rollback and blocks ([rollback.md](rollback.md)) |
| `internal/deploys` | manual deploys and cancellation ([ADR 0019](decisions/0019-manual-deploys-and-cancellation.md)) |
| `internal/notify` | Slack, webhook and GitHub deployment notifications, and the gate commit status mirror ([notifications.md](notifications.md)) |
| `internal/github` | GitHub App client ([below](#github-access)) |
| `internal/api` | JSON API ([api.md](api.md)) |
| `internal/web` | server-rendered UI ([ui.md](ui.md)) |
| `internal/auth` | roles, API tokens, sign-in, sessions, CSRF ([authentication.md](authentication.md)) |
| `internal/server` | HTTP lifecycle, `/healthz`, `/readyz`, graceful shutdown |
| `internal/metrics` | Prometheus metrics on a private registry ([metrics.md](metrics.md)) |
| `internal/logging`, `internal/buildinfo` | the injected `*slog.Logger`; version, commit and Go version |
| `*/storetest`, `*/githubtest`, `*/registrytest`, `*/argocdtest` | test fakes: per-test Postgres schemas, a fake GitHub API and repository, a fake OCI registry, a fake Kubernetes API for Applications |

## Dependency rules

The design is ports and adapters. Consumers declare small interfaces; `cli serve` wires concrete types into them.

Allowed internal imports:

| Package | May import |
| --- | --- |
| `core`, `kube`, `github`, `registry`, `promquery`, `server`, `logging`, `buildinfo`, `windows`, `pathglob` | nothing internal |
| `engine`, `pods`, `store` | `core` |
| `jobs` | `kube` |
| `argocd` | `core`, `kube` |
| `retry` | `core`, `engine` (it implements `engine.FailurePolicy`) |
| `gitops`, `notify` | `core`, `github` |
| `queue`, `locks`, `rollback`, `deploys` | `core`, `store` |
| `intake` | `core`, `github`, `pathglob`, `store` |
| `auth` | `core`, `github`, `store` |
| `metrics` | `buildinfo` |
| `config` | `core`, `github`, `logging`, `pathglob`, `windows` |
| `gates` | `core`, `config`, `metrics`, `promquery` |
| `api` | `core`, `store`, `gates`, `locks`, `rollback`, `deploys` |
| `web` | `core`, `store`, `auth`, `locks`, `rollback`, `deploys`, `buildinfo` |
| `cli` | anything |

- No adapter imports `engine` or another adapter except as listed. Anything that only translates types for the engine lives in `cli`.
- `api` and `web` read `store` read models and send commands through services (`locks`, `rollback`, `deploys`). `cli` wraps those services so the engine is woken after the transaction commits.
- Every action is audited with `(*store.Store).RecordAudit` on the transaction-bound store, in the same `InTx` as the action. Consumers declare a one-method port for it.
- No package-level mutable state, no `init()`, no `slog.SetDefault`. The logger and clock are passed through constructors. Exceptions: the link-time `buildinfo` variables, and the store, which uses Postgres `now()` as the clock all replicas share ([database.md](database.md#clock)).
- `context.Context` is the first parameter of anything that does I/O or may block. Errors are wrapped with `%w` and inspected with `errors.Is`/`errors.As`.

## Engine ports

`internal/engine` imports only `core` ([engine.md](engine.md), [ADR 0012](decisions/0012-deployment-engine.md)). Its ports are in `internal/engine/ports.go` and `failure.go`:

| Port | Implemented by | Purpose |
| --- | --- | --- |
| `DeploymentStore` | `cli.engineStore` over `*store.Store` | read, transition, record lineage, time in state, retry state |
| `DigestResolver` | `cli.digestResolver` over `registry.Resolver` | tag to digest |
| `PinWriter` | `cli.pinWriter` over `*gitops.Writer` | pin, abandon, read the current pin |
| `SyncWatcher` | `*argocd.Watcher` | wait for synced and healthy, one-shot check, health |
| `GateEvaluator` | `*gates.Evaluator` | evaluate a phase |
| `BlockList` | `*rollback.Service` | blocked versions and their git trailers |
| `AutoRollbacker` | `cli.autoRollbacks` over `(*rollback.Service).Automatic` | fail a deploy and queue its rollback in one transaction |
| `Notifier` | `*notify.Dispatcher` | queue a notification; no error result, so it can never block a deploy |
| `Metrics` | `cli.engineMetrics` over `metrics.Recorder` | deployment counters |
| `FailurePolicy` | `*retry.Policy` (default `engine.FailPolicy`) | retry or fail a deploy that did not become healthy |

There is no queue port: `queue.Runner` claims, heartbeats and releases, and a terminal transition deletes the queue entry in the same transaction. There is no lock port: the claim skips frozen deploys and the `lock` gate reads freezes.

## Registry resolution

`internal/registry` resolves a repository and tag to a digest with go-containerregistry.

- The engine calls `ResolveCommit`, which requires the tag to be the full 40-character lowercase commit SHA. `doorstep image resolve` uses `Resolve`, which accepts any valid tag. Nothing defaults to `latest`.
- It sends `HEAD /v2/<name>/manifests/<tag>` accepting OCI and Docker indexes and manifests, so a multi-arch image resolves to its index digest. It falls back to `GET` only when `HEAD` gives no verdict.
- Each call times out after 30 s. There is no cache and no retry in the adapter; the engine retries.
- Credentials come from one Docker `config.json` (`registry.credentials_file`), re-read on every lookup so a rotated Secret applies without a restart. Keys are `host[/path-prefix]`; the longest whole-segment prefix wins. See [configuration.md](configuration.md#registry-credentials).

| Error | Cause | Engine behaviour |
| --- | --- | --- |
| `ErrNotFound` | `404` on the manifest | image not pushed yet: keep waiting |
| `ErrDenied` | `401`/`403` after auth | usually wrong credentials; GHCR and Docker Hub also answer this for a private repository that does not exist yet |
| `ErrInvalidReference` | bad repository, tag or SHA | never retried |
| none | network, timeout, `429`, `5xx` | transient: retried |

## Merge and CI detection

`internal/intake` decides when a commit merged to an app's branch becomes a deployment. Webhooks and the poller feed it.

```
push to app branch ──► Track: under the app's row lock, record it only if it is still the branch head;
                       every other open commit of the app is superseded
check event / poll ──► Reevaluate: read checks once per repository and SHA
                       ──► Evaluate(required checks) → pending | success | failure
                       ──► migration flags (apps with `migrations` only; fails closed)
                       ──► Settle: save the evaluation if newer; if success and not blocked,
                           enqueue the deployment in the same transaction
```

- **Newest commit wins, in git order.** Webhooks arrive out of order and can be replayed, so a push is recorded only if its SHA is the branch head when checked under the app's row lock. A recorded head supersedes every other open commit, so a slow CI run on an older commit never deploys after a newer push. If the newest commit is red, nothing deploys until a green one follows. A force-push back to a superseded commit reopens it.
- **Exactly once, never on a stale snapshot.** Settlement saves an evaluation only if its snapshot was read after the stored one, and enqueues in the same transaction. Replicas need ordinary NTP clock agreement.
- **States.** A tracked commit is `pending`, `success` or `failure`; none is terminal, so a CI re-run can turn a red commit green. A commit is closed once enqueued, skipped or superseded.
- **Blocked commits** are not enqueued; the commit stays open and deploys after an unblock on the next check event or poll ([rollback.md](rollback.md#blocks)).
- **Skipped commits.** A green commit whose changes since the app's deploy baseline (its newest succeeded deployment) all match its ignore paths is recorded as skipped instead of enqueued. A block wins over a skip; any read error deploys ([configuration.md](configuration.md#commits-that-change-nothing-deployable), [ADR 0024](decisions/0024-skip-commits-that-change-nothing-deployable.md)).
- **Migration flags.** For apps with a `migrations` policy, every commit since the last deploy is inspected before settling. On a read error the commit is not enqueued, `doorstep_migration_detection_failures_total` rises and the next event or poll retries ([rollback.md](rollback.md#detection)).
- **Evaluation rules** are in [configuration.md](configuration.md#required-checks). When every app on a SHA lists `required_checks`, only those check names are fetched.
- **Enqueued deployment.** Kind `deploy`, image tag = full commit SHA.
- **Not here.** Intake has no timeout for commits that stay pending; the `checks` gate has one.
- **Errors** for one app do not block others. Intake does not retry itself: redeliveries, later events and the poller do.

### Webhooks and polling

Operator setup is in [github-app.md](github-app.md#webhooks); the decision is [ADR 0010](decisions/0010-webhooks-and-polling-safety-net.md).

- **Webhook** `POST /webhooks/github` is mounted only when a webhook secret is configured, outside sign-in. The body is capped at 5 MiB and the HMAC signature is checked before parsing. Handled `push`, `check_run`, `check_suite`, `status` and installation events; anything else gets `200`. Work runs with a 25 s timeout and survives a GitHub hang-up; GitHub stops waiting after 10 s, so a slow delivery can show as timed out in GitHub although doorstep finished it.
- **Deduplication.** Only `push` deliveries are recorded (`webhook_deliveries`). A completed ID answers `200` duplicate, one in progress `409`, a failure `500` and releases the ID so a manual redelivery works. Rows older than seven days are swept hourly.
- **Polling** (`intake.poll_interval`, default `1m`, `0` disables, minimum `10s`) reads each followed branch head, records heads intake does not track, then re-evaluates up to 100 open commits, least recently evaluated first. One replica polls per interval via a lease on `intake_poll_state`; a replica that dies mid-cycle delays polling until its lease expires.
- **Installation events** evict cached installation lookups on the receiving replica; others recover through the one-hour cache.
- Metrics: `doorstep_webhook_deliveries_total`, `doorstep_intake_poll_cycles_total` ([metrics.md](metrics.md)).

## State machine and concurrency

```
                                     ┌──┐ retry: same pin, new window
                                     ▼  │
queued → resolving → pinning → syncing ─┴→ verifying → succeeded
                                              │
                                              └────► failed
```

- `queued` and every active state can move to `failed`. `queued` fails when a `before` gate fails; the engine evaluates `before` gates while the deployment is still `queued`, so a deploy waiting for a window does not hold its target ([engine.md](engine.md#before-gates-hold-the-deployment-in-queued)).
- Any non-terminal deployment can be `cancelled`. A `queued` or `resolving` one can be `superseded` by a newer deploy of the same target.
- Terminal: `succeeded`, `failed`, `cancelled`, `superseded`. Active: `resolving`, `pinning`, `syncing`, `verifying`. At most one active deployment per target, enforced by a partial unique index.
- `syncing → syncing` is the only self-transition: an automatic retry of the same pin, which restarts the sync deadline ([engine.md](engine.md#retry-before-rollback)).
- A rollback is a separate deployment of kind `rollback` with `rollback_of_id`, queued at higher priority, through the same states ([ADR 0002](decisions/0002-rollback-is-a-new-deployment.md)). Requesting one cancels the in-flight deploy and queued deploys of the blocked commit. With `auto_rollback: true`, failing a deploy, queuing its rollback and blocking the version happen in one transaction ([rollback.md](rollback.md#automatic-rollbacks)).
- Every transition is a compare-and-set on `(id, from_state)` recorded in history in the same transaction; a lost race returns `core.ErrStateConflict` ([database.md](database.md#transitions-and-lineage)).
- Every step is idempotent and resumable. After a restart a worker re-claims the deployment and re-runs the current step: pinning compares the digest in git first, and the sync wait resumes with the remaining time.
- Workers claim with `SELECT ... FOR UPDATE SKIP LOCKED` and a heartbeat lease on the database clock. An expired lease makes the entry claimable again, so a crashed replica never wedges a target ([database.md](database.md#claiming-work)).
- Queue order per target: in-flight first, then priority (`normal` 0, `urgent` 100, `rollback` 200), then oldest. Urgent never preempts an in-flight deployment. Claiming batches queued deploys up to `deploy.max_batch`; rollbacks never batch ([queue.md](queue.md), [ADR 0003](decisions/0003-queue-batching-and-urgent.md)).
- Enqueueing a deploy is idempotent per app and commit while one is queued or in flight.
- `LISTEN/NOTIFY` is only a wake-up hint; runners also poll every 5 s.
- A live freeze lock stops queued deploys from being claimed; in-flight deployments and rollbacks are not blocked ([locks.md](locks.md), [ADR 0004](decisions/0004-freeze-locks.md)).

Postgres is the only stateful dependency, and running several replicas is safe.

## GitHub access

`internal/github` is the only package that talks to GitHub: a small REST client for one GitHub App.

- Installation IDs are looked up per repository (cached 1 h), so one App serves repositories of many owners without per-owner configuration. Installation tokens are cached per installation and refreshed 5 minutes before expiry.
- Owner, repository, branch and file path names are validated before they reach a URL.
- Requests and redirects to any host other than the configured API URL are refused. Tokens never leave the package.
- Responses are capped at 10 MiB, the HTTP timeout is 30 s, and nothing retries inside the client; engine steps retry.
- Webhook signatures (`X-Hub-Signature-256`) are verified in constant time.

Setup and permissions: [github-app.md](github-app.md).

## Library choices

| Concern | Choice | Reason |
| --- | --- | --- |
| HTTP routing | `net/http` `ServeMux` | method and path patterns cover what is needed |
| Logging | `log/slog` | stdlib, structured, injectable; depguard bans other loggers |
| CLI | `spf13/cobra` | help, flags and completion; no globals, no viper |
| Postgres | `jackc/pgx/v5` | native `LISTEN/NOTIFY`, hand-written SQL, no ORM |
| Migrations | `pressly/goose/v3` Provider over `embed.FS` | forward-only SQL, no global state, session lock for concurrent starts |
| Config file | `go.yaml.in/yaml/v3` with `KnownFields(true)` | strict decoding catches typos; the Node API also does byte-preserving GitOps edits |
| Deploy windows | `robfig/cron/v3` parser, five fields; `time/tzdata` embedded | same syntax as CronJobs and Argo CD sync windows; zones resolve the same everywhere ([ADR 0011](decisions/0011-built-in-gates-and-deploy-schedules.md)) |
| Kubernetes | hand-written client (`internal/kube`) | one get and one watch per wait; avoids client-go and argo-cd modules ([ADR 0008](decisions/0008-kubernetes-rest-client.md)) |
| Registry | `google/go-containerregistry` | registry auth and token exchange are not hand-rolled; its `DefaultKeychain` is not used |
| GitHub | hand-written client; `crypto/rsa` JWT, `crypto/hmac` | a small set of endpoints, auditable |
| Metrics | `prometheus/client_golang`, private registry | standard exposition, no global registry |
| Prometheus queries | hand-written client (`internal/promquery`) | two endpoints do not justify the Prometheus modules ([ADR 0013](decisions/0013-prometheus-query-gate.md)) |
| Web UI | `html/template`, vendored htmx | no CDN, no JavaScript build |
| UI auth | `coreos/go-oidc`, `golang.org/x/oauth2` | OIDC verification is not hand-rolled |

## Release and self-hosting

Version tags (`vX.Y.Z`) build a signed, attested `linux/amd64` and `linux/arm64` distroless image, tagged with the version and the full commit SHA, never `latest` ([releasing.md](releasing.md)). doorstep can deploy its own upgrades by following `main` ([self-hosting.md](self-hosting.md), [ADR 0022](decisions/0022-self-hosting-follows-main.md)); migrations stay compatible for one release ([ADR 0023](decisions/0023-one-release-schema-compatibility.md)).

## Security posture

- **GitHub.** One GitHub App per owner with *Only select repositories*; the repository selection limits reach. One-hour installation tokens live in memory only and are sent only to the configured API host. Commits are attributed to and signed as the App.
- **Pins.** Written through the Contents API with the blob SHA for optimistic concurrency: no clone, no git binary, no SSH keys, no writable volume. Only regular files up to 1 MiB. Values written into commit messages are checked for control characters, so trailers cannot be injected. Only digests are pinned, never tags.
- **Pull request mode** merges only doorstep's own pull request: same repository, exactly the pin file, byte-equal to doorstep's edit, merge pinned to the checked head SHA ([gitops.md](gitops.md#pull_request)).
- **Webhooks.** HMAC-SHA256 verified in constant time before parsing or storing; 5 MiB cap; no unsigned mode.
- **Outbound notifications.** 10 s timeout, no redirects. Slack and webhook URLs are treated as credentials: read per send, never logged. Generic webhooks are signed (`X-Doorstep-Signature-256`). Private addresses are allowed.
- **Kubernetes.** Default RBAC is `get`, `list`, `watch` on Argo CD Applications ([install.md](install.md#rbac)). The opt-in `job-gate` component adds `get` on Jobs ([install.md](install.md#validation-jobs)); `pod-diagnostics` adds `list` on Pods. doorstep never patches, syncs or refreshes anything, and `internal/kube` has no write methods. The ServiceAccount token is re-read per request, sent only to the API server, with no redirects or proxies. Kubeconfigs are used only when named, and credential plugins never run ([argocd.md](argocd.md#connecting-to-the-cluster)).
- **Registry credentials** come only from the configured file: no `$HOME/.docker`, no `DOCKER_CONFIG`, no credential helpers. They are sent only to the matching registry and redacted in logs.
- **Secrets** are never inline in configuration: they come from environment variables or `*_file` paths, are read (capped at 64 KiB) each time they are used, and are not kept in memory.
- **Authentication.** API tokens and session tokens are stored only as SHA-256 hashes. Session-authenticated unsafe requests need `http.CrossOriginProtection` and a per-session CSRF token. Sign-in uses PKCE, `state` and `nonce`, deny-by-default role mapping and a path-only return URL. Roles govern operating doorstep, not what ships ([authentication.md](authentication.md), [ADR 0007](decisions/0007-authentication-and-roles.md)).
- **Web UI.** Strict CSP, no inline script or style, htmx with eval off, everything escaped ([ui.md](ui.md#security)).
- **Audit.** `audit_log` is append-only, enforced by a trigger.
- **HTTP server.** Read-header, read, write and idle timeouts, a header size limit and panic recovery.
- **Supply chain.** Release images are cosign-signed with provenance and SBOM attestations ([releasing.md](releasing.md)). CI pins actions by commit SHA and runs with a read-only token.

## HTTP surface

The main listener (default `:8080`) serves:

| Path | Purpose |
| --- | --- |
| `GET /healthz` | liveness: `200` while the process serves |
| `GET /readyz` | readiness: Postgres ping (2 s timeout, cached 1 s); `503` on failure or once shutdown begins. Errors are logged, never returned |
| `/api/v1/...` | JSON API, authenticated ([api.md](api.md)) |
| `GET /auth/login`, `GET /auth/callback`, `POST /auth/logout` | sign-in, only when a provider is configured ([authentication.md](authentication.md#the-sign-in-flow)) |
| `POST /webhooks/github` | GitHub webhooks, signature-verified, only with a webhook secret ([github-app.md](github-app.md#webhooks)) |
| `GET /`, `/apps/{app}`, `/deployments/{id}`, `/locks`, `/audit`, `/tokens` and form `POST`s | web UI ([ui.md](ui.md)) |
| `GET /static/{file}` | UI assets |

`/metrics` is on a separate listener (default `:9090`, `--metrics-listen-addr`) that also answers `/healthz` and `/readyz`; setting the address empty mounts it on the main listener instead ([metrics.md](metrics.md)). `/healthz`, `/readyz`, `/metrics` and the webhook are outside sign-in; everything else goes through the authentication middleware.

On `SIGINT` or `SIGTERM` the server turns not ready, keeps serving for the shutdown delay (default 5 s) so load balancers drain it, then waits up to the shutdown timeout for in-flight requests. A second signal exits immediately.

## Testing strategy

- Standard library `testing` only, table-driven, `t.Parallel`, `httptest`. Always with `-race` and shuffled order (`just test`).
- Engine logic is tested against hand-written fakes of every port. Integration tests run `serve` end to end against Postgres and the GitHub, registry and Argo CD fakes, including two replicas handing a deployment over mid-sync.
- Postgres tests read `DOORSTEP_TEST_DATABASE_URL`, skip when it is unset, and get an isolated schema each. CI sets `DOORSTEP_TEST_REQUIRE_DATABASE=true` so a missing database fails the build ([development.md](development.md)).
- Timers in the queue runner, poller and sweepers run on a fake clock in `testing/synctest` bubbles.
