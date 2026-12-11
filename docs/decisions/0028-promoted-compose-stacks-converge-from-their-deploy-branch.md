# 0028: Promoted Compose stacks converge from their deploy branch

- Status: Accepted
- Date: 2026-12-11

## Context

[ADR 0025](0025-promoted-apps-deploy-through-forward-only-branches.md) gives software that exists only in the GitOps repository a queue, gates, rollback and blocks: doorstep writes forward-only promotion commits to `deploy/<app>`, and an Argo CD Application that tracks that branch applies them. Not everything a GitOps repository deploys runs in the cluster. It can also hold Docker Compose stacks for a Compose host outside the cluster, each a directory with a `compose.yml` (images pinned by digest and bumped by a dependency bot), configuration files and `.env` values decrypted from the repository's secrets. A configuration-management run copies a stack's files to the host and runs `compose up`, and CI runs it on every merge to `main` that changes host configuration, refusing any push to `main` that is not the merge commit of a merged pull request. No Argo CD Application exists for these stacks, so doorstep has nothing to promote through: a merged update is live as soon as the converge runs, with no queue, freeze lock, gate, rollback or block.

Some of those stacks are not ordinary workloads. A Compose host can run any of these classes:

- a datastore the cluster or doorstep itself depends on, such as a Postgres holding the cluster's datastore or doorstep's database, so restarting it briefly takes away what depends on it, and one that fails to start takes those with it;
- a backup store, which cannot back itself up;
- a registry or cache the cluster pulls images through;
- stateless services, and services whose data can be rebuilt.

Applications that migrate state on start (a database schema, an application's data directory, a store's metadata, a Postgres major version) cannot be rolled back by restoring the previous `compose.yml`.

Constraints:

- doorstep never applies anything and never triggers a sync; git is the only thing doorstep writes that changes what runs ([ADR 0001](0001-go-and-core-design.md), decision 2). It holds no credential for the host and no key for the repository's secrets.
- Its Kubernetes access is read-only apart from the opt-in backup gate ([ADR 0008](0008-kubernetes-rest-client.md), [ADR 0015](0015-migration-aware-releases.md)), and a stack outside the cluster has no Kubernetes object to read.
- The doorstep App holds *Contents* write and *Checks* read on the GitOps repository, but not *Workflows* or *Actions* write. It commits to `main` itself (pin commits, and pull requests it merges). Pushes made with its installation token trigger GitHub Actions, and the workflow files on `deploy/<app>` are carried forward unchanged from the branch's earlier head ([ADR 0025](0025-promoted-apps-deploy-through-forward-only-branches.md)).
- The GitOps repository cannot protect any ref ([ADR 0025](0025-promoted-apps-deploy-through-forward-only-branches.md)).
- The GitOps repository's CI runners may run inside the cluster, so they can depend on a datastore or registry stack on the host. Runners that take pushes to `main` can be kept apart from those that run pull request code.
- The host may have Docker but no general-purpose runtime; configuration management reaches it over SSH with secrets decrypted in CI.

## Decision

### A promoted app synced by a check run

A promoted app ([ADR 0025](0025-promoted-apps-deploy-through-forward-only-branches.md)) is synced either by an Argo CD Application (`argocd`, as before) or by a GitHub check run (`promote.sync.check: <name>`, with `promote.sync.timeout`, which defaults to 10 minutes like `argocd.sync_timeout`). The two are exclusive. For a check-synced app, ADR 0025 and [ADR 0026](0026-promoted-app-versions-and-blocks.md) apply unchanged in the branch, the promotion commits and their trailers, candidacy, blocks rebuilt from the branch log, foreign heads, `migrations`, queueing, freeze locks and before gates, with the differences below. The check of the sources an Application reads has no Application and does not run.

### What applies a promotion

The GitOps repository's CI applies it. A push to `deploy/<app>` runs a workflow there; the file on the deploy branch is a thin trigger that calls a reusable workflow on `main` by reference, so the converge logic is `main`'s even though the trigger file is frozen on the branch. "From `main`" here and below means `main`'s newest first-parent commit that a pull request merged whose author is not the doorstep App, not `main`'s tip: doorstep's token can commit to `main`, and the tip could carry unreviewed code to the host. The reusable workflow has two jobs.

The first job decides whether to converge, and converges nothing when it declines:

- The pushed commit must still be the head of `deploy/<app>`. A re-run of an older run, or a run that starts after a newer write, applies nothing, so an older version never goes back on the host behind the branch.
- The pushed commit must carry a `Doorstep-App-Commit` trailer. The onboarding commit, which has none, converges nothing.
- Its tree must equal, outside `.github/workflows`, the tree of the `main` commit that trailer names, and that commit must be on `main`'s first-parent history.
- For each of the app's `promote.paths`, the newest first-parent commit of `main` at or before that commit that changed the path must be the merge commit of a merged pull request whose author is not the doorstep App. doorstep commits to `main` itself, so being on `main` alone would let its token promote content nobody reviewed. The check passes when a pull request someone else authored last changed the path. Content doorstep wrote to `main` earlier, which that pull request carries in its base, passes without itself having been reviewed. That is the same trust the converge from `main` places in `main`.

The second job, the apply job, is the one `promote.sync.check` names. Its check run is reported as `<caller job> / <called job>`, and that full name is the configured value. It takes a lock on the host, held by every converge that changes the host (the one from `main` included) for as long as it runs, and checks the head again once it holds it. Then it converges only that stack with `compose up --wait`, so the result includes the stack's Compose healthchecks. The job fails only when the converge itself fails. When anything before the converge goes wrong (the head moved, the lock wait ran out, the host could not be reached, secrets could not be decrypted, or a datastore's dump failed) it applies nothing and cancels its own run, so the check run ends `cancelled`. That is not a result to doorstep, so a fault a rollback would hit too never starts one. The lock wait and `--wait-timeout` are bounded so that the job always ends before `promote.sync.timeout`. The job does not remove the images of the stack's earlier deployed versions from the host, so a rollback pulls nothing. Runs for one stack share a concurrency group that never cancels an older run; serialisation across stacks and with the converge from `main` is the host lock's, not GitHub's concurrency groups, which drop pending runs.

The apply job runs only on runners reserved for pushes to `main`, never on one that also runs pull request jobs, because it holds the repository's secrets key and SSH access to the host. Those runners take pushes to `deploy/*` as they take pushes to `main`.

### What comes from `main` instead

Three things a converge uses stay outside `deploy/<app>` and reach the host from `main` without doorstep, as ADR 0025's Application manifest does:

- The reusable workflow, the configuration-management role and the toolchain. A stack's own definition (its files, directories and post-`up` commands) lies under its `promote.paths` and is promoted. A rollback applies the earlier definition with the current role.
- The environment file. The whole `.env`, secret or not, is read from `main` at converge time and is never promoted: the tree comparison and the promotion leave it out, and it is not among `promote.paths`, because one file cannot be split between two appliers without each rewriting the other's output. A rotated secret reaches the host when it merges, together with the cluster's consumers of the same value: the converge from `main` writes the `.env` of every promoted stack and recreates a stack whose `.env` changed, under the host lock. Promotions and rollbacks neither carry nor revert the environment file.
- The list of promoted stacks. The converge from `main` skips promoted stacks apart from their `.env`, and removing a stack from that list hands it back to the converge from `main`.

### How doorstep learns the stack is synced

doorstep reads check runs on exactly the deployment's promotion commit through the Checks API it already uses for `required_checks`. It counts only check runs created by the GitHub Actions app, named `promote.sync.check`, and started no earlier than one minute before the deployment's move to `pinning`, which allows for clock skew between GitHub and doorstep. The newest such run, by start time and then by run id, decides:

- `success`: the deploy is reached;
- `failure` or `timed_out`: the converge failed in the apply job;
- `cancelled`, `skipped`, `neutral`, `stale` or `action_required`: not a result. doorstep keeps waiting for a newer run;
- no completed run by `promote.sync.timeout`: the sync failed at its deadline.

A check run on a descendant of the promotion commit does not count. For a check-synced app a rollback always writes a commit, even when the target's tree equals the head's, so every rollback gets a fresh converge and a fresh check run instead of an old one on the head.

doorstep does not retry a check-synced sync: the retries of [ADR 0017](0017-retry-before-rollback.md) re-observe Argo CD and pods, and nothing here can be observed again without a new converge. Re-running the apply job from GitHub before the deadline makes a newer check run on the same commit, and the head check keeps that safe. A failure of the apply job is version-caused (decision `version_caused`) and eligible for automatic rollback ([ADR 0020](0020-automatic-rollback.md)). A deadline with no completed apply run is transient (decision `not_retryable`), and so is one where only runs that are not results completed. That covers a trigger that never fired, a refused tree, a runner that never started, a fault before the converge and a CI outage, and none of them is eligible, so a CI outage does not turn into a failed deploy plus a failed rollback.

### Gates that apply

What a check-synced app runs is visible to doorstep only through the check run and through metrics. Configuration validation refuses the gates and settings that read Argo CD or Kubernetes objects for it: `argocd`, `health`, `soak` and `job`, and staging ([ADR 0027](0027-ephemeral-staging-before-the-prod-pin.md)), whose second copy on the same host and ports would collide. It also refuses `retry`, since such a sync is never retried. Pod diagnostics is a server-wide setting, so it is not refused; it never reads a check-synced app, whose failures are classified without pods. Its after gates have no default, and they are `prometheus` and `external`. Watching a stack for a while after it starts is the prometheus gate's `initial_delay` and `success_threshold`: blackbox probes of the stack's endpoints, the host exporter's `up` and the stack's own metrics. `backup`, `lock`, `schedule` and `external` work as before gates.

### Rollback and flagged releases

A rollback is a forward commit on `deploy/<app>` with the target's tree, as in ADR 0025, applied by the same workflow and confirmed by the same check run. A release that migrates state on start is flagged with `migrations` ([ADR 0015](0015-migration-aware-releases.md)). It is never rolled back automatically, and rolling back across it needs `--confirm-migration-rollback`. How each class of stack uses that:

| Stack class | Flagged | Automatic rollback |
| --- | --- | --- |
| Stateless | never | yes |
| Migrates its own data on start, rebuildable or not | changes to `compose.yml` (image bumps) | for unflagged changes |
| A registry or cache the cluster pulls through | changes to `compose.yml` (image bumps) | for unflagged changes |
| A backup store | every change under its paths | never (every promotion is flagged) |
| A datastore the cluster or doorstep depends on | every change under its paths | never (every promotion is flagged) |

Datastore and backup-store promotions also take a `schedule` gate that confines them to a deploy window.

A datastore stack's backup before a promotion is the stack's own dump, not a doorstep `backup` gate. The apply job runs the stack's dump of every database once, under the host lock, immediately before it recreates the container, and converges nothing if the dump fails. The dump is named for its promotion commit and kept until a later promotion of the stack succeeds, so a re-run, a later failed promotion or a rollback never replaces the dump taken before the last good version was left. Taken that way, the dump lands on the host's own disk, next to the stack's scheduled dumps and with any key material its restore needs, so restoring it needs neither the cluster nor doorstep. A dump started from the cluster would depend on the cluster that a failed datastore can take down.

### When the stack being promoted is what doorstep and CI run on

Promoting a datastore that holds doorstep's store or the cluster's datastore restarts what depends on it. The promotion commit is already written when the restart begins, and the sync signal lives on GitHub. While its database is unreachable doorstep makes no progress on any deployment, because claims and transitions are Postgres writes. When the store returns, the deployment is claimed again and resumes in `syncing`. The sync deadline counts from the deployment's entry into `syncing`, but a resumed deployment reads the check runs once before it applies the deadline, so a converge that finished during a store outage longer than `promote.sync.timeout` is still judged by its check run.

A datastore that does not come back can take doorstep, the Kubernetes API and in-cluster runners with it. A broken registry or cache the cluster pulls through stops new runner pods from pulling their images. In both cases neither doorstep nor CI can roll the stack back, and recovery is from a workstation, in this order:

1. If the failed release changed data the earlier version cannot read, such as a Postgres major version, restore the dump the apply job took before the restart, with the key material kept beside it.
2. Converge the stack from the tree of its last succeeded promotion commit, named explicitly, which is the one converge allowed to apply something other than the head of `deploy/<app>`.
3. Once doorstep is back, the failed deployment ends at its failed run or its deadline. Request a confirmed rollback to the version the host now runs. Its commit makes `deploy/<app>` name that version again, and its converge finds the host already matching and recreates nothing. The branch is never pushed to by hand, since a foreign head stops every later promotion.

### Onboarding

There is no Application whose synced revision would place the branch. When a check-synced app is configured and `deploy/<app>` does not exist, doorstep creates it at the head of `main`, and that commit is the onboarding commit. That is the same path as an Argo CD-synced app whose Application reports no synced revision ([ADR 0025](0025-promoted-apps-deploy-through-forward-only-branches.md), "Onboarding and leaving"). The push runs the trigger, which converges nothing because the onboarding commit has no `Doorstep-App-Commit`.

There is no tracking window: doorstep cannot observe when the converge from `main` stops applying the stack, so it queues promotions from the start. A merge that lands before the switch is converged from `main` and also promoted, which converges the same content again. The first version is installed ungated. The trigger file must be on `main` before the branch is created, since the branch carries its onboarding commit's workflow files.

## Options considered

### How a promoted stack reaches the host

#### The GitOps repository's CI converges each push to `deploy/<app>` (chosen)

Pros:

- doorstep's only write is the promotion commit it already makes. There is no new credential, permission or write path, and ADR 0008 is unchanged.
- The converge is the one the GitOps repository already trusts, with its secrets, SSH access and runner isolation; it moves from `main` to `deploy/<app>` for promoted stacks only.
- The check run is on exactly the promotion commit, a signal as precise as Argo CD's synced revision, read through an API doorstep already uses.
- The merge check keeps the GitOps repository's rule that only reviewed, merged content reaches the host, even though doorstep's token writes `main`.
- Rollback, blocks, foreign heads, the branch log and migration flags are ADR 0025's.
- Push-triggered, so a promotion starts converging within seconds.

Cons:

- Depends on GitHub Actions and on runners that may run in the cluster. Recovery of the stacks those runners depend on (a datastore, a registry or cache) is from a workstation, without doorstep.
- No continuous reconciliation: a stack changed on the host by hand stays changed until its next promotion, unless the GitOps repository re-applies each deploy branch's head on a schedule, under the host lock and the head check.
- The trigger file on `deploy/<app>` is frozen at onboarding; the reusable workflow it calls carries everything that changes.
- doorstep cannot retry a failed converge; an operator re-runs it, or the deployment fails.
- The role, the workflow and secrets reach promoted stacks from `main`, ungated, and a rollback pairs an earlier stack definition with the current role.
- The GitOps repository's side grows: the merge and head checks, the host lock, the skip list and runner isolation for `deploy/*`, healthchecks, and the workstation recovery path.

#### An executor outside the cluster: a GitHub-hosted runner with network access to the host, or a self-hosted runner on the host

The same workflow and check run, run where a failed datastore or registry does not take the runner down.

Pros:

- CI can still roll back the stacks the cluster depends on, and recovery needs no workstation.
- A GitHub-hosted runner shares no machine with pull request code.

Cons:

- For a private GitOps repository, GitHub-hosted runners spend the account's monthly minutes, which run out, and then GitHub refuses to start the job, which makes promotions and rollbacks stop at the end of the month. They also need a network path to the host.
- A runner on the host puts the secrets key and a runner registration on the host, and runs as a component the host's stacks share disks and Docker with.
- Either one is a second runner setup to maintain for a handful of rare converges.

#### A sync agent on the host that follows the deploy branches

An Argo CD-like agent (a small custom one, Komodo or doco-cd, run as a pinned stack of its own) polls `deploy/<app>`, applies changes and reports the applied commit, as a commit status or an HTTP endpoint doorstep reads. Portainer CE is weighed separately below.

Pros:

- Pull-based and continuous: drift is corrected.
- Keeps applying while the cluster and its CI runners are down, the very case a failed datastore or registry creates.
- Needs no SSH access from CI.
- Mirrors the Argo CD model, so what runs is reported by the thing that applied it.

Cons:

- A new component on the host to install, pin, upgrade and monitor, which cannot promote itself safely.
- The host needs a GitHub credential and the key that decrypts `.env` values, or the secrets move out of the encrypted files into the agent's own store.
- Its status is a new interface for doorstep: a new client and credential, or a GitHub token on the host that can post statuses.
- Compose-level appliers do not run the configuration-management role's other steps (directories, ownership, post-`up` commands such as creating databases and buckets), which then split between two tools.
- The merge check, head check and host lock would have to be rebuilt in the agent.

#### Portainer CE's Git-backed stacks

Portainer CE's stacks can follow a Git branch, so each stack would track `deploy/<app>` and doorstep would read the stack's state through Portainer's API. The facts below are from Portainer 2.45.4's source and documentation.

Pros:

- Where Portainer already runs on the host, there is nothing new to install.
- It keeps applying while the cluster and its CI runners are down, the case a failed datastore or registry creates.
- Pull-based, with redeploy on a new commit, and no SSH access needed from CI.

Cons:

- It refuses a repository that contains any symlink (`noSymlinkFS` in `api/git/git.go`), so a GitOps repository that tracks one cannot be used.
- Relative-path volumes are a Business Edition feature: `stackutils.IsRelativePathStack` returns false in CE ([docs](https://docs.portainer.io/advanced/relative-paths)). A stack that bind-mounts files from the repository needs them.
- It has no templating, no directory ownership, no post-deploy commands or hooks and no health wait (no `compose --wait`). Most of the configuration-management role would stay, so each stack would have two appliers.
- The only secrets path that works without changes is the stack's environment, which `GET /api/stacks` returns in clear. CE has no read-only role, so the token doorstep would read status with could also read every secret and redeploy or delete stacks.
- It deploys whatever is on the branch, with no check that the content was merged through a reviewed pull request.

Its one real advantage, independence from the cluster, is also available without these limits: an agent on the host that runs the same configuration-management role, or a CI executor outside the cluster.

#### doorstep runs the converge or `compose up` itself

Pros:

- Most direct: doorstep sees the command's result and can retry it.
- No dependency on CI or an agent.

Cons:

- Breaks ADR 0001 decision 2: doorstep would hold root-equivalent SSH access to the host and the repository's secrets key, and would apply changes rather than write git.
- A compromised or buggy doorstep could run anything on a host that may hold the cluster's datastore.
- doorstep would carry a configuration-management tool or a Compose client, and the host's quirks.
- What ran is the output of a command, not a commit anyone can read.

#### A GitHub deployment triggers the converge, without a deploy branch

doorstep already creates GitHub deployments in the GitOps repository; an `on: deployment` workflow would converge the deployment's `main` commit.

Pros:

- No deploy branch; the workflow file is `main`'s at the deployed commit.
- The deployment's environment names the stack.

Cons:

- A GitHub deployment would change what runs, so doorstep's writes that change deployment state would no longer be git alone, and `source.deployments: false` would silently stop deploys.
- No branch log: what runs, rollbacks and blocks are not readable from git, and blocks cannot be rebuilt after losing Postgres, as ADR 0025 requires.
- A rollback is a deployment of an older `main` commit, and nothing in git says the host runs content `main` no longer has.
- Deployments are created before the pin step, so the trigger fires at the wrong point of doorstep's state machine.

#### A scheduled converge that reads the deploy branches, with an applied-revision metric

The converge from `main`, or a timer, applies every promoted stack from its deploy branch head, and a metrics exporter on the host reports the commit each stack runs.

Pros:

- No push trigger and no frozen workflow file on the deploy branches.
- Reconciles continuously, and the metric shows what runs from the host's side.

Cons:

- Every promotion and rollback waits for the schedule.
- The signal depends on the host's exporter, which may itself be a promoted stack, and on Prometheus scraping it, so a stale scrape looks like an unsynced deploy.
- A failed apply shows only as a metric that never changes, with no conclusion or log link.

#### Running the stacks in the cluster instead

Pros:

- They become ordinary Argo CD-synced promoted apps.

Cons:

- A datastore the cluster itself depends on cannot run inside it, and a backup store is kept off the cluster on purpose.

### What doorstep reads as "synced"

- **The apply job's check run on the promotion commit (chosen):** it gives the exact commit, a conclusion and a log link, read with an existing client and permission. It reports what CI did, not what the host runs now. The head check, and fresh runs only, keep the two from drifting apart through re-runs.
- **An `external` gate report posted by the workflow:** works without code, but "synced" becomes a gate rather than the `syncing` state. The workflow needs a doorstep token and a network path, and the deploy counts as reached before the host applied anything.
- **A commit status posted by the workflow:** equivalent to the check run, with one more token step and nothing gained.
- **A Prometheus metric naming the applied commit:** reflects the host's state, but may depend on a promoted stack and on scrape timing, and gives no failure reason.

The CI converge was chosen because it keeps every write doorstep makes a git write, reuses the GitOps repository's existing trust in its converge (merge checks, runner isolation, secrets handling), and gives a sync signal on the exact promotion commit. Its costs are accepted as smaller than an agent's new credentials and component on the host or a runner that stops when the month's minutes run out: dependence on CI that may run in the cluster, a workstation recovery path for the stacks CI depends on, no continuous reconciliation and no retry by doorstep. The options that run commands or create deployments break ADR 0001's write boundary or ADR 0025's branch log.

## Consequences

- Compose stacks on a host outside the cluster get the queue, freeze locks, gates, rollback, blocks and migration flags of promoted apps through the same deploy branches. doorstep's writes stay the same reviewable list. A push to `deploy/<app>` now also starts a CI apply, so the GitOps repository's workflows, and the merge and head checks in them, become part of doorstep's trust boundary.
- doorstep gains a second sync source beside the Argo CD watcher. Promoted apps are no longer all Argo CD Applications, so configuration validation, the gate set, retries and rollback eligibility depend on the sync source ([ADR 0011](0011-built-in-gates-and-deploy-schedules.md), [ADR 0012](0012-deployment-engine.md), [ADR 0017](0017-retry-before-rollback.md), [ADR 0020](0020-automatic-rollback.md), [ADR 0027](0027-ephemeral-staging-before-the-prod-pin.md)).
- A mistake on the GitOps repository's side, such as a trigger that does not fire or a check name that differs, fails promotions at their sync deadline as a transient failure, never as a rollback.
- Health after the sync is only what Prometheus can see. A stack with no probe or metric is judged by its Compose healthcheck at converge time and nothing after.
- Promoting a datastore that holds doorstep's store or the cluster's datastore interrupts what depends on it for the length of a restart. A datastore or a registry the runners pull through that does not come back cannot be rolled back by doorstep or CI when the runners depend on it. That is accepted: those promotions are flagged, a datastore's is windowed and dumped on the host first, and the recovery steps end with doorstep's branch naming what the host runs.
- A backup store cannot back itself up, so a failed backup-store promotion is recovered by a confirmed rollback, with no backup taken in front of it.
- A secret rotation (or any other environment change) reaches promoted stacks ungated and is never rolled back with them, so a rotation stays in step with its consumers in the cluster.
- A rollback of a registry or cache stack pulls no images, because the earlier ones stay on the host; pruning them by hand removes that.
- A runner lost mid-job reads as a failed check run, which can trigger an automatic rollback of a stack not flagged `migrations` (see the failure rule above). This is a known gap.
- When GitHub Actions or the runners are down, check-synced apps neither promote nor roll back, and their deployments end transient at `promote.sync.timeout`.
