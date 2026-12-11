# 0011: Built-in gates and deploy schedules

- Status: Accepted
- Date: 2026-12-10

## Context

The gate framework (registry, evaluator, sticky results, timeouts, rollback skips; see [gates.md](../gates.md)) needs the gate types the configuration names (`checks`, `health`, `soak`) and two that hold deploys over time: manual freezes and recurring windows ("no deploys on Friday evening").

Several choices are costly to reverse: the schedule format enters every configuration file, and the health and soak policy decides when a deploy is rolled back, where a false failure rolls back a healthy release. Constraints: gates see only their own previous result, all state lives in gate evidence (no new tables), several replicas may evaluate the same gate, the image is distroless, and `core` imports nothing.

## Decision

- **Five built-in types**, registered by `gates.RegisterBuiltins(registry, gates.Builtins{...})`:

  | Type | Phase | Kind | On rollback | Default timeout |
  | --- | --- | --- | --- | --- |
  | `checks` | before | `ci` | skipped | `30m` |
  | `lock` | before, staging | `lock` | skipped | none |
  | `schedule` | before | `schedule` | per gate | none |
  | `health` | after, staging | `argocd` | runs | `10m` |
  | `soak` | after, staging | `soak` | skipped | `duration` + `10m` |

  The default gates are `before: [checks]`, `after: [health]` (no after gate for a check-synced promoted app), and for an app with staging enabled `staging: [{name: staging-health, type: health}]`, named apart from the after `health` gate because gate names are unique per app across phases. In the `staging` phase ([ADR 0027](0027-ephemeral-staging-before-the-prod-pin.md)) `health` and `soak` read the run's staging Application instead of `argocd.application`, and a gate without an explicit `timeout` runs until the remaining `staging.timeout` (default `30m`) instead of its type's default. `lock` is not configured in the staging phase; doorstep appends a `staging-lock` gate of that type as the phase's last gate, which holds a staged deployment before its pin while a freeze covers the app (ADR 0027, decision 13). `health` and `soak` read an Argo CD Application, so configuration validation refuses them for a promoted app synced by a check run, which has none; its after gates are `prometheus` and `external` ([ADR 0028](0028-promoted-compose-stacks-converge-from-their-deploy-branch.md)).
- **Deploy windows are a `schedule` gate configured inline**: `timezone` (default `UTC`), `apply_to_rollbacks` (default `false`) and `windows`, each `{effect: allow|deny, cron, duration, timezone, name}`. No top-level catalog of named schedules; YAML anchors share window lists.
- **Semantics mirror Argo CD sync windows.** A window is active at *now* when a firing *t* satisfies *t* ≤ *now* < *t* + `duration`. Any active deny window holds the deploy; otherwise, if the gate has allow windows, one must be active. Holding is `pending`, never `failed`, so the deployment waits at the head of its queue. A pass is sticky, so windows stop the start of a deploy, not one in flight.
- **Rollbacks pass schedules by default.** The schedule gate is registered without `SkipOnRollback` and returns `skipped for rollback` itself unless `apply_to_rollbacks: true`.
- **Cron parsing uses `github.com/robfig/cron/v3`**, parser only: five fields, no descriptors (`@daily`, `@every`), `TZ=`/`CRON_TZ=` prefixes rejected so the zone comes only from configuration. It sits behind the leaf package `internal/windows`, used by `config` to validate and `gates` to evaluate. Time zones are IANA names; `Local` is rejected; `time/tzdata` is embedded.
- **Gates own their ports**: `TrackedChecks` (`*store.Store`), optional `LiveChecks` (intake's check source and evaluation rules), `FreezeReader` (`*locks.Service`) and `ApplicationReader`, which returns a gates-owned `Application` of plain strings (sync status, revision, health, health message, operation phase) and `ErrApplicationNotFound`. The composition root adapts `argocd` to it.
- **Health policy.** Passed when `Synced`, `Healthy` and no operation `Running`. Failed only when `Degraded` is observed one minute or more after first seen (`degraded_since` in evidence). `degraded_since` is carried through every state that is not synced and healthy and cleared only by a synced and healthy observation, so a workload flapping between `Degraded` and `Progressing` fails after the grace rather than at the timeout. Everything else is pending until the timeout. The revision is not compared with the pin commit; that is the engine's syncing step. While Argo CD cannot reach a repository, the Application is not judged at all and `degraded_since` is cleared ([ADR 0017](0017-retry-before-rollback.md), decision 4).
- **Soak policy.** The soak gate reads the Application itself. Its clock starts at the first synced-and-healthy observation (`healthy_since`), is not reset by `Progressing` or `OutOfSync`, is reset by any `Degraded` observation, and is carried only from a `pending` previous result. It passes once `duration` has elapsed and the Application is healthy at that moment, and fails on the same one-minute `Degraded` grace. While Argo CD cannot reach a repository the clock is reset as for `Degraded`, but nothing fails ([ADR 0017](0017-retry-before-rollback.md), decision 4).
- **One injected clock.** Gates take `Now` from `Builtins` and store timestamps as RFC 3339 UTC.

## Options considered

### Schedule as its own gate type with inline windows (chosen)

The whole definition stays in `config.Gate`, which is all a gate factory receives, following the per-type settings pattern. Argo CD users know the window model. Cost: repetition across apps, which YAML anchors cover.

### Fold windows into the `lock` gate or freeze locks

One concept for "held", but a freeze has an owner, a reason and an audit trail while a window is configuration. Mixing them blurs metrics and the API and needs a synthetic owner.

### A top-level catalog of named schedules

Less repetition, but more configuration surface, cross-references to validate and a catalog in the factory signature. Rejected.

### Hand-rolled cron parsing

A parser plus next-firing search is a few hundred lines of daylight saving edge cases. `robfig/cron` has no dependencies and is what Kubernetes CronJobs and Argo CD use. It has no previous-firing function, but one call suffices: a window is active when the first firing after *now* − `duration` is not after *now*.

### Skip schedules on rollback through `SkipOnRollback`

`SkipOnRollback` is per type, so a per-gate opt-in would change `Definition` and `Binding`. Returning `skipped` from the gate uses what the evaluator already accepts.

### Use core types for Argo CD state

Plain strings are what the Application status holds, keep `gates` independent of the `argocd` package's types, and the adapter is a few lines.

### Fail health on the first `Degraded`, or compare revisions

Failing at once rolls back a fix deployed to an already degraded app, because Argo CD briefly reports the old state after a sync. A revision comparison is wrong in a GitOps repository shared by several apps, where another app's pin moves the revision.

### Soak keyed off the health gate's result, or reset on any non-healthy state

Gates cannot see other gates' rows, and reading Argo CD directly lets soak catch a delayed regression. Resetting on every `Progressing` blip would never finish soaking an autoscaling app. `Degraded` does reset: a soak that passed across a degraded stretch would certify a release that was not healthy for `duration`.

## Consequences

- `serve` enables every built-in gate with one call and four dependencies.
- A `schedule` gate can keep the before phase pending for days; the engine releases the claim with a delay while it is pending rather than holding a lease ([ADR 0012](0012-deployment-engine.md)).
- `lock` is opt-in, so existing configurations keep their gate rows and statuses. The queue claim remains the enforcement point for freezes ([ADR 0004](0004-freeze-locks.md)).
- `soak` times out by default (`duration` + `10m`), so an Application that never becomes healthy fails the deploy instead of holding the target forever.
- The embedded time zone database adds about 450 KB.
- A health regression shorter than one minute is tolerated, and one longer fails even while Argo CD is still converging. `Progressing` or `OutOfSync` observations do not extend the grace; only synced and healthy ends it.
- Cron firings in a daylight saving gap are skipped and those in an overlap fire twice, as in `robfig/cron`, Kubernetes CronJobs and Argo CD; this is documented, not corrected.
- Windows, health grace and soak state survive restarts and replica changes because they live in evidence and configuration; no migration.
