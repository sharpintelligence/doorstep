# Decisions

This directory holds architecture decision records (ADRs). An ADR records one decision that is expensive to reverse, why it was made and what was given up. ADRs explain why; the [architecture document](../architecture.md) describes what exists now.

## Index

| ADR | Title | Status | Date |
| --- | --- | --- | --- |
| [0001](0001-go-and-core-design.md) | Go, and doorstep's core design | Accepted | 2026-11-23 |
| [0002](0002-rollback-is-a-new-deployment.md) | A rollback is a new deployment | Accepted | 2026-11-23 |
| [0003](0003-queue-batching-and-urgent.md) | Queue batching and urgent deploys | Accepted | 2026-11-23 |
| [0004](0004-freeze-locks.md) | Freeze locks stop new deploys, not recovery | Accepted | 2026-11-23 |
| [0005](0005-pin-commits-and-trailers.md) | Pin commits, byte-preserving edits and trailers | Accepted | 2026-11-23 |
| [0006](0006-notifications-are-best-effort.md) | Notifications are best effort | Accepted | 2026-11-23 |
| [0007](0007-authentication-and-roles.md) | Authentication and roles | Accepted | 2026-11-24 |
| [0008](0008-kubernetes-rest-client.md) | A small Kubernetes REST client, one get and watch per wait | Accepted | 2026-11-24 |
| [0009](0009-blocks-in-postgres-mirrored-to-git.md) | Blocks live in Postgres and are mirrored to git | Accepted | 2026-11-24 |
| [0010](0010-webhooks-and-polling-safety-net.md) | Webhooks plus a polling safety net | Accepted | 2026-11-24 |
| [0011](0011-built-in-gates-and-deploy-schedules.md) | Built-in gates and deploy schedules | Accepted | 2026-11-24 |
| [0012](0012-deployment-engine.md) | The deployment engine | Accepted | 2026-11-24 |
| [0013](0013-prometheus-query-gate.md) | Prometheus query gate | Accepted | 2026-11-24 |
| [0014](0014-external-gates-and-commit-status-mirror.md) | External gates and the commit status mirror | Accepted | 2026-11-24 |
| [0015](0015-migration-aware-releases.md) | Migration-aware releases | Accepted | 2026-11-24 |
| [0016](0016-validation-job-gate.md) | The validation Job gate reads a PostSync hook | Accepted | 2026-11-24 |
| [0017](0017-retry-before-rollback.md) | Retry before rollback | Accepted | 2026-11-24 |
| [0018](0018-server-rendered-web-ui.md) | Server-rendered web UI | Accepted | 2026-11-24 |
| [0019](0019-manual-deploys-and-cancellation.md) | Manual deploys and cancellation | Accepted | 2026-11-24 |
| [0020](0020-automatic-rollback.md) | Automatic rollback | Accepted | 2026-11-24 |
| [0021](0021-mvp-acceptance-evidence.md) | MVP acceptance evidence | Accepted | 2026-11-24 |
| [0022](0022-self-hosting-follows-main.md) | Self-hosting follows main | Accepted | 2026-11-28 |
| [0023](0023-one-release-schema-compatibility.md) | One-release schema compatibility | Accepted | 2026-11-24 |
| [0024](0024-skip-commits-that-change-nothing-deployable.md) | Skip commits that change nothing deployable | Accepted | 2026-11-30 |

## When to write one

Write an ADR for a decision that is expensive to reverse or that constrains other packages:

- Language or runtime.
- Datastore.
- Trust boundaries, meaning what doorstep is allowed to write to.
- The shape of the public API or the configuration format.
- The security model.
- Replacing a core dependency.

Do not write one for routine library picks, internal refactors or anything cheap to undo. Those belong in the architecture document or the pull request description.

## Process

1. Copy the template below to `NNNN-kebab-title.md`, using the next four-digit number. Numbers are never reused.
2. Open it as Proposed in the pull request that implements or precedes the change.
3. Set the status to Accepted when the pull request merges, and add a row to the index above.
4. ADRs describe the design as it is now, and no two may contradict each other. To change a decision, amend its ADR in place (context, decision, options and consequences, and the date), and amend every other ADR and document it contradicts in the same pull request. Do not keep the old decision as a superseded record: an agent or reader would act on it. Git history keeps earlier versions.
5. An ADR records a decision, the options weighed and its consequences for the design. It is not a to-do list: follow-up work, deferred ideas and "revisit later" notes belong in the issue tracker (beads), not in the ADR.

The founding ADR, 0001, is an exception: it was written as Accepted with its index row in place, because the project had no earlier decisions to review it against.

## Statuses

- Proposed: under discussion in an open pull request.
- Accepted: in force.

There are no other statuses, and ADRs are never deleted. An architectural decision changes by amending its ADR (rule 4); a decision that could simply stop applying was not architectural and does not belong in an ADR.

## Template

```markdown
# NNNN: Title

- Status: Proposed
- Date: YYYY-MM-DD

## Context

What problem or force prompts this decision, and what constraints apply.

## Decision

What we will do, stated in the present tense.

## Options considered

Each option weighed, including the one chosen, with the trade-off that decided it.

## Consequences

What becomes easier, what becomes harder, and what risks are accepted.
```
