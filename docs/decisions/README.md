# Decisions

Architecture decision records (ADRs): one decision each that is expensive to reverse, why it was made and what was given up. ADRs explain why; the [architecture document](../architecture.md) describes what exists.

## Index

| ADR | Title | Status | Date |
| --- | --- | --- | --- |
| [0001](0001-go-and-core-design.md) | Go, and doorstep's core design | Proposed | 2026-12-16 |
| [0002](0002-rollback-is-a-new-deployment.md) | A rollback is a new deployment | Accepted | 2026-12-05 |
| [0003](0003-queue-batching-and-urgent.md) | Queue batching and urgent deploys | Accepted | 2026-12-11 |
| [0004](0004-freeze-locks.md) | Freeze locks stop new deploys, not recovery | Accepted | 2026-12-05 |
| [0005](0005-pin-commits-and-trailers.md) | Pin commits, byte-preserving edits and trailers | Accepted | 2026-12-08 |
| [0006](0006-notifications-are-best-effort.md) | Notifications are best effort | Accepted | 2026-12-08 |
| [0007](0007-authentication-and-roles.md) | Authentication and roles | Proposed | 2026-12-16 |
| [0008](0008-kubernetes-rest-client.md) | A small Kubernetes REST client, one get and watch per wait | Accepted | 2026-12-06 |
| [0009](0009-blocks-in-postgres-mirrored-to-git.md) | Blocks live in Postgres and are mirrored to git | Accepted | 2026-12-06 |
| [0010](0010-webhooks-and-polling-safety-net.md) | Webhooks plus a polling safety net | Accepted | 2026-12-05 |
| [0011](0011-built-in-gates-and-deploy-schedules.md) | Built-in gates and deploy schedules | Accepted | 2026-12-10 |
| [0012](0012-deployment-engine.md) | The deployment engine | Accepted | 2026-12-11 |
| [0013](0013-prometheus-query-gate.md) | Prometheus query gate | Accepted | 2026-11-24 |
| [0014](0014-external-gates-and-commit-status-mirror.md) | External gates and the commit status mirror | Accepted | 2026-12-09 |
| [0015](0015-migration-aware-releases.md) | Migration-aware releases | Accepted | 2026-12-06 |
| [0016](0016-validation-job-gate.md) | The validation Job gate reads a PostSync hook | Accepted | 2026-12-09 |
| [0017](0017-retry-before-rollback.md) | Retry before rollback | Accepted | 2026-12-10 |
| [0018](0018-server-rendered-web-ui.md) | Server-rendered web UI | Accepted | 2026-12-06 |
| [0019](0019-manual-deploys-and-cancellation.md) | Manual deploys and cancellation | Accepted | 2026-12-08 |
| [0020](0020-automatic-rollback.md) | Automatic rollback | Accepted | 2026-12-10 |
| [0021](0021-mvp-acceptance-evidence.md) | MVP acceptance evidence | Accepted | 2026-12-08 |
| [0022](0022-self-hosting-follows-main.md) | Self-hosting follows main | Accepted | 2026-12-06 |
| [0023](0023-one-release-schema-compatibility.md) | One-release schema compatibility | Accepted | 2026-11-24 |
| [0024](0024-skip-commits-that-change-nothing-deployable.md) | Skip commits that change nothing deployable | Accepted | 2026-12-05 |
| [0025](0025-promoted-apps-deploy-through-forward-only-branches.md) | Promoted apps deploy through forward-only deploy branches | Accepted | 2026-12-11 |
| [0026](0026-promoted-app-versions-and-blocks.md) | A promoted app's version is the content of its paths | Accepted | 2026-12-06 |
| [0027](0027-ephemeral-staging-before-the-prod-pin.md) | Ephemeral staging before the prod pin | Accepted | 2026-12-10 |
| [0028](0028-promoted-compose-stacks-converge-from-their-deploy-branch.md) | Promoted Compose stacks converge from their deploy branch | Accepted | 2026-12-11 |
| [0029](0029-an-allowlisted-approver-can-merge-into-a-promoted-app-s-source-branch.md) | An allowlisted approver can merge into a promoted app's source branch | Proposed | 2026-12-16 |

## When to write one

For a decision that is expensive to reverse or constrains other packages: language or runtime, datastore, trust boundaries (what doorstep may write to), the shape of the public API or configuration format, the security model, or replacing a core dependency.

Not for routine library picks, internal refactors or anything cheap to undo; those go in the architecture document or the pull request description.

## Process

1. Copy the template below to `NNNN-kebab-title.md` with the next four-digit number. Numbers are never reused.
2. Set it to Proposed and add a row to the index. It stays Proposed until the maintainer has read it, which may happen before or after a pull request is opened.
3. A pull request that contains a Proposed ADR is opened as a draft. Once the maintainer approves the ADR, set it to Accepted (in the ADR and the index) and update its date; only then can a pull request that also contains the implementation be marked ready for review. A pull request that contains only the ADR may be merged while the ADR is still Proposed.
4. ADRs describe the design as it is now and must not contradict each other. To change a decision, amend its ADR in place (context, decision, options, consequences and date) and, in the same pull request, every other ADR and document it contradicts. Do not keep the old decision as a superseded record; readers and agents would act on it. Git history keeps earlier versions.
5. An ADR records a decision, the options weighed and its consequences. Follow-up work, deferred ideas and "revisit later" notes go in the issue tracker (beads), not the ADR.
6. Wording is impersonal: no "we", no "the owner wants" or "the user chose", no names. State the requirement or the reason itself.

ADR 0001 was written directly as Accepted, since there were no earlier decisions to review it against.

## Statuses

- Proposed: written, not yet approved by the maintainer.
- Accepted: approved by the maintainer; in force once merged.

No other statuses, and ADRs are never deleted. A decision changes by amending its ADR (rule 4); one that could simply stop applying was not architectural.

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
