# 0019: Manual deploys and cancellation

- Status: Accepted
- Date: 2026-12-08

## Context

Merges deploy themselves through intake. Operators still need to deploy a specific commit by hand (redeploy a known good build, push a hotfix ahead of the queue) and to stop a queued or running deployment, identically from the API, the web UI and the CLI. [ADR 0001](0001-go-and-core-design.md) makes the merge the approval and [ADR 0007](0007-authentication-and-roles.md) says no role can deploy an unmerged commit. GitHub serves fork and pull request commits through the parent repository's API, so a SHA existing in the repository proves nothing about review. Releases may be flagged as migrations ([ADR 0015](0015-migration-aware-releases.md)), and the backup gate and rollback confirmation rely on that flag.

## Decision

1. **One command service, `internal/deploys`, modelled on `internal/rollback`.** `Deploy(Request) (Result, error)` and `Cancel(CancelRequest) (Deployment, error)` run over a `Repository` port with `InTx` that `*store.Store` satisfies, and write their audit row (`deploy.request`, `deploy.cancel`) in the same transaction. It imports only `core` and `store`. `cli` wraps it in `announcingDeploys`, which calls `Engine.Queued` for a created deployment and `Engine.Cancelled` after a cancel, once committed. The API and UI (and so the CLI) get the same wrapped service.
2. **Only commits on the followed branch.** The commit must be a full 40-character SHA reachable from the app's configured branch: `cli` implements the `Commits` port with the branch head and a GitHub compare (`HeadContainsBase`). An unknown commit is `404`, one not on the branch `409 commit_not_on_branch`. Required checks are not re-read at request time; the `before`-phase `checks` gate still applies.
3. **Migrations and blocks as for merges.** Migration detection is intake's own (`intake.Service.MigrationFlag`, through a `Migrations` port). It runs before the transaction and fails closed: if it or GitHub cannot answer, nothing is queued and the request answers `503` with `Retry-After`; a file comparison that can never be read (a missing base commit, a truncated list) flags the deploy instead ([ADR 0015](0015-migration-aware-releases.md)). Inside the transaction, after locking the app's row, a block on the commit refuses the request with `409 blocked`. For a promoted app the request is not checked against content blocks; the engine refuses a blocked candidate in `resolving` ([ADR 0026](0026-promoted-app-versions-and-blocks.md)).
4. **Deduplicated, optionally urgent, attributed to the API.** The deploy is queued through `EnqueueDeployment` at normal or urgent priority; an active deploy of the same commit is returned instead (`200`, `created: false`, priority raised when urgent). The source is `api` for all three entry points; `requested_by` tells a user from a token.
5. **Any unfinished deployment can be cancelled.** Cancel refuses a terminal deployment with `409 not_cancellable`, locks the app's row and transitions from the state it read to `cancelled` with `cancelled by <actor>[: reason]`, retrying up to three times on a state conflict. Deploys and rollbacks alike, in any non-terminal state.
6. **Endpoints.** `POST /api/v1/apps/{app}/deployments` (`{commit_sha, urgent, reason}`) and `POST /api/v1/apps/{app}/deployments/{number}/cancel` (`{reason}`), both for `deployer`; `POST /api/v1/deployments/{id}/cancel` cancels by the global id ([ADR 0005](0005-pin-commits-and-trailers.md)). `doorstep deploy` calls the first; `doorstep cancel <app> <number>` the second and `doorstep cancel --id <id>` the third. A created deployment answers with `Location` set to its app-scoped path.

## Options considered

### Accept any commit that exists in the repository

A deployer could then ship a fork or unmerged pull request commit, which ADR 0001 rules out. The compare primitive already exists, so the guard costs two GitHub calls.

### Re-evaluate required checks at request time

Duplicates the `checks` gate and would refuse a redeploy whose old check runs have expired from GitHub.

### Skip migration detection for manual deploys, or fail open

A hand-deployed release without the flag would bypass the backup gate and rollback confirmation that operators opted into. Reusing intake's detection keeps one implementation; failing closed matches intake.

### A new source value such as `ui` or `manual`

Needs a check-constraint migration and records nothing `requested_by` and the audit row do not. `api` is what rollback requests use.

### Restrict cancel to queued deploys

The engine already treats `cancelled` as reachable from every active state and handles the lost compare-and-set; refusing would push operators to a rollback when they only want the deploy to stop.

## Consequences

- Manual deploys need the GitHub App to read the source repository and, with migration detection, its pull requests; during a GitHub outage manual deploys are refused rather than unguarded.
- A cancelled deployment that already pinned leaves its version in git until a rollback or newer deploy replaces it; the UI and docs say so.
- No schema migration and no configuration.
- API, UI and CLI cannot drift apart: one service, one decorator.
