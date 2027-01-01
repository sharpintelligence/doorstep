# 0001: Go, and doorstep's core design

- Status: Accepted
- Date: 2026-12-31

## Context

Argo CD keeps the cluster matching git. It does not decide which build goes into git, in what order, who holds the lock, whether the deploy worked, or what to do when it did not. Homelabs fill that gap with image updater bots or hand-edited tags, which leave no queue, no record and no rollback. doorstep fills it: it watches app CI, queues and locks deploys per app, writes image digests to the GitOps repository (commit or pull request), or promotes third-party apps described in the GitOps repository through per-app deploy branches ([ADR 0025](0025-promoted-apps-deploy-through-forward-only-branches.md)), waits for Argo CD to report synced and healthy, checks gates and rolls back by committing the previous version.

### Principles

- Merge is the approval. A change merged to the app's main branch that passes its checks is deployed; there is no separate approval step. A person merges, or, where it is configured, doorstep merges on the word of an allowlisted approver after checking the change itself ([ADR 0029](0029-an-allowlisted-approver-can-merge-into-a-promoted-app-s-source-branch.md)).
- Small footprint: one Go binary plus Postgres, for amd64 and arm64.
- One instance serves several GitHub users and organizations.
- Every check is a recorded gate, mirrored to GitHub commit statuses.
- Rollback is a forward commit plus a recorded block on the bad version.

### Prior art

- [Shopify Shipit](https://github.com/Shopify/shipit-engine): deploy queue, per-stack locks, merge-driven deploys, rollback.
- [Akuity Kargo](https://github.com/akuity/kargo): promoting immutable artifacts into GitOps repositories.
- [Argo GitOps Promoter](https://github.com/argoproj-labs/gitops-promoter): pull request promotion with commit statuses as gates.
- [GitHub's deploy practice](https://github.blog/engineering/deploying-branches-to-github-com/): merge as approval, locks and a queue, deploy then verify.
- [Slack's deploy process](https://slack.engineering/deploys-at-slack/): health and metric gating with automatic stop and rollback.

## Decision

### 1. doorstep is written in Go

Go is the Argo ecosystem's language, client-go and go-github are the reference clients for doorstep's two APIs, and Go cross-compiles a static binary to linux/amd64 and linux/arm64. The standard library covers HTTP, TLS, JSON and structured logging.

Trade-off: less compile-time safety than Rust and more error-handling boilerplate.

### 2. doorstep sits upstream of what applies deployments and never writes deployment state itself

A hard invariant: git is the source of truth for what runs. Deployment state is which images run with which manifests and Argo CD sync state, or for a promoted Compose stack on a host outside the cluster what that host runs; doorstep changes it only through git. It never applies manifests, never changes workloads and never triggers or patches Argo CD syncs. A push to a check-synced app's `deploy/<app>` starts the GitOps repository's own CI apply, which converges only reviewed, merged content and only the branch's head, so that repository's workflows are part of the trust boundary ([ADR 0028](0028-promoted-compose-stacks-converge-from-their-deploy-branch.md)); doorstep holds no credential for the host and starts no workflow by any other means. Its Kubernetes access is read-only (get, list and watch on Argo CD Applications, plus the opt-in reads recorded in [ADR 0016](0016-validation-job-gate.md) for Jobs and [ADR 0017](0017-retry-before-rollback.md) for pods) except for one opt-in write ([ADR 0015](0015-migration-aware-releases.md)): before a migration release it may instantiate a backup whose spec is already in git, a Job from a named CronJob's job template or a CloudNativePG Backup of a declared cluster. doorstep never writes a spec of its own and never modifies existing objects. The one delete is of CloudNativePG Backup records doorstep itself created, labelled as its own, for the same cluster and app, completed, beyond the newest few; never another object, and never backup data, since deleting a Backup leaves its data in the object store. RBAC cannot restrict `create` to named objects, nor `list` or `delete` to labelled ones, so these rules are enforced by doorstep's code, and binding the role trusts doorstep with running pods in that namespace. Its only write targets are:

- the GitOps repository (a commit, or a pull request doorstep merges itself; where delegated merge is configured, the squash merge of a listed author's pull request into a promoted app's source branch or a listed repository, [ADR 0029](0029-an-allowlisted-approver-can-merge-into-a-promoted-app-s-source-branch.md); for promoted apps, creating `deploy/<app>` branches and commits on them through the Git Data API, never changing a workflow file, [ADR 0025](0025-promoted-apps-deploy-through-forward-only-branches.md); for apps with staging, creating a dedicated orphan staging branch through the Git Data API and committing and deleting per-run parameter files on it directly, which a user-owned ApplicationSet renders into staging environments, [ADR 0027](0027-ephemeral-staging-before-the-prod-pin.md)),
- GitHub commit statuses and deployments,
- its own Postgres database,
- notification endpoints,
- with the backup role bound, Jobs created from a named CronJob and CloudNativePG Backups, in the namespaces it is bound in, and deletes of older Backups doorstep created there.

The list is checkable in review and in the RBAC manifests, and rules out calling the Argo CD sync API.

Inbound, every GitHub webhook is verified with HMAC-SHA256 against `X-Hub-Signature-256`; unsigned or mismatched requests are rejected. Replicas coordinate through Postgres (row claims, leases and advisory locks), never a Kubernetes Lease, because a Lease is a cluster write.

In pull request mode doorstep merges its own pull request once the GitOps repository's required checks pass, with the same GitHub App installation that commits in direct mode (contents and pull request write on the GitOps repository, nothing else). Waiting for a human merge would add a second approval; the approval is the merge on the app repository.

Trade-off: doorstep cannot repair the cluster or a host, so recovery is bounded by Argo CD's sync, or for a check-synced app by the GitOps repository's CI.

### 3. Git is the source of truth

The desired version is the image digest pinned in the GitOps repository at the Application's target revision, together with the `?ref=` of the app's remote manifests where `gitops.pin_source_ref` is set ([ADR 0005](0005-pin-commits-and-trailers.md)), or, for a promoted app, the content of the app's paths at `deploy/<app>` ([ADR 0026](0026-promoted-app-versions-and-blocks.md)); what runs is read from the Application's status, or for a check-synced promoted app from the apply check run on its promotion commit ([ADR 0028](0028-promoted-compose-stacks-converge-from-their-deploy-branch.md)). Images are pinned by digest, not tag. Postgres holds operational state (queue, locks, history, gate results) but the cluster is never reconciled from it.

Rollback targets and blocks live in Postgres. Blocks are mirrored to git as `Doorstep-Block` and `Doorstep-Unblock` trailers on pin and promotion commits, an audit record that git history alone can show ([ADR 0009](0009-blocks-in-postgres-mirrored-to-git.md)); doorstep does not rebuild state from them, with one exception: when Postgres has no deployment of a promoted app, its blocks are rebuilt from the `deploy/<app>` log, because its deploy branch differs from `main` on purpose after a rollback and would otherwise promote the rolled-back change again ([ADR 0025](0025-promoted-apps-deploy-through-forward-only-branches.md)).

Merge is the approval, so doorstep has no approval UI and no role model for what ships. Review of the merge, with GitHub branch protection where the repository's plan offers it, is the access control. Delegated merge ([ADR 0029](0029-an-allowlisted-approver-can-merge-into-a-promoted-app-s-source-branch.md)) keeps that rule and changes only who can decide to merge: an approver on an allowlist, for pull requests into a promoted app's source branch or a listed repository that doorstep has verified. It is off by default, and no role grants it. A GitOps repository without protection cannot restrict any ref to doorstep; its administrators and installed GitHub Apps are accepted as its only writers ([ADR 0025](0025-promoted-apps-deploy-through-forward-only-branches.md)).

Trade-off: two stores must stay consistent, and git wins when they disagree.

### 4. Gates are recorded data

Every check that can hold or fail a deploy (CI, a lock, Argo CD synced and healthy, soak, a metric query, human approval through an `external` gate) is a gate: a named record with status, timestamps and evidence, persisted per deploy and mirrored to a commit status. No check exists only as control flow or a log line.

Trade-off: more schema and more writes than inline checks.

### 5. Rollback is a forward commit

A rollback is a new commit (or pull request, per the app's mode) that re-pins the previously deployed digest, or for a promoted app a forward commit on `deploy/<app>` that restores the target's content ([ADR 0025](0025-promoted-apps-deploy-through-forward-only-branches.md)), through the same queue, lock and gate path as a deploy. It takes over the lock from the failing deploy, which is cancelled, and goes to the head of the queue. It skips the CI and soak gates, which the previous digest already passed, but still waits for synced and healthy. doorstep records a block on the bad digest, or for a promoted app on the reverted change's files ([ADR 0026](0026-promoted-app-versions-and-blocks.md)), so it is not queued again until cleared. A rollback is never a history rewrite, force-push or Argo CD rollback, because those make the cluster diverge from git and fight auto-sync.

Trade-off: a rollback takes as long as Argo CD's sync and health, like a deploy.

## Options considered

### Run Shopify Shipit

The model doorstep borrows most from. It is a Rails engine needing Ruby, Redis and a database, runs deploy scripts with deploy credentials and has no GitOps pin or Argo CD health model. Too heavy, and on the wrong side of decision 2's trust boundary.

### Adopt Akuity Kargo

Capable and Argo-native, but runs as CRDs, controllers, an API server and a UI in the cluster it deploys to. More than a homelab needs, and built for multi-stage promotion rather than a per-app queue with locks.

### Adopt Argo GitOps Promoter

Closest in philosophy (pull requests, commit statuses as gates, git as truth), but an in-cluster controller around hydrated environment branches. It does not watch app CI, queue deploys per app or roll back, which is what doorstep exists for.

### Read status from the Argo CD API with a read-only token

Avoids a ServiceAccount and RBAC, but makes Argo CD's API server a runtime dependency, needs a long-lived token issued and rotated in Argo CD, has no watch as efficient as Kubernetes', and is one misconfiguration away from a role that can sync. A get/list/watch Kubernetes role is easier to audit.

### Build in Rust

Memory safety and a stronger type system, but kube-rs and octocrab trail client-go and go-github, cross-compilation is harder and Argo contributors know it less. I/O-bound orchestration gains little.

### Build in Go (chosen)

See decision 1.

### Comparison

| | Runtime footprint | Where state lives | Writes to cluster | Approval model | Rollback |
| --- | --- | --- | --- | --- | --- |
| Shipit | Rails app, Redis, relational database | Its own database | Yes, through deploy scripts | Merge-driven, with optional checks | Re-deploy an earlier revision |
| Kargo | Controllers and API server in the cluster | CRDs in the cluster | Yes, and it patches Argo CD Applications to trigger syncs | Stage promotion rules | Promote earlier Freight |
| GitOps Promoter | Controller in the cluster | CRDs in the cluster, plus git | Yes, its in-cluster controller writes CRDs and status | Pull requests and commit statuses | Not a focus |
| doorstep | One binary plus Postgres, outside or inside the cluster | Git for desired state, Postgres for history | Never deployment state; read-only Argo CD access, optionally starts backups | Merge is the approval | Forward commit plus a block |

## Consequences

### Positive

- Small attack surface: no cluster write credentials beyond the opt-in, per-namespace backup role.
- Works with any Argo CD setup, no CRDs.
- Complete audit trail: git holds what shipped, gate records hold why.
- Runs on a Raspberry Pi class node or outside the cluster.
- Deploy and rollback share one code path.

### Negative

- Recovery speed is bounded by Argo CD's sync, or for a check-synced app by the GitOps repository's CI.
- Postgres is required and is a second state store beside git.
- Read-only access still needs a ServiceAccount and RBAC.
- GitHub-only and Argo CD-only by design.

### Accepted risks

- The GitHub App credential with write access to the GitOps repository is the high-value secret; scope it per installation and owner.
- A forward-commit rollback of an image app needs the previous digest to still be in the registry.
- doorstep's view of health is only as good as Argo CD's.

Where doorstep sits and what it touches is in the [architecture document](../architecture.md).
