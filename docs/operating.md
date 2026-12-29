# Operating

Everything here works from the web UI, the CLI ([commands](configuration.md#cli)) or the [API](api.md). Changes are audited; the UI's Audit page shows who did what.

## Deploys

A green commit at the head of the followed branch is queued automatically. Each app runs one deployment at a time:

- **Batching.** When a deploy starts, the newest of the first `deploy.max_batch` queued commits runs and the older ones become `superseded`.
- **Skips.** A commit that changes only documentation or repository files ends as `skipped` instead of deploying ([details](configuration.md#commits-that-change-nothing-deployable)).
- **Manual deploys.** `doorstep deploy blog <sha>` queues a commit on the app's branch, for example to redeploy an older one. A commit already queued or running returns that deployment.
- **Urgent.** `--urgent` runs next, ahead of normal deploys, and supersedes older queued ones so a hotfix is not followed by a deploy that reverts it. Nothing is ever interrupted mid-flight.
- **Cancel.** `doorstep cancel blog 7` stops an unfinished deployment. A digest already pinned stays pinned until a rollback or newer deploy replaces it.

A deploy that is not healthy within `argocd.sync_timeout` is retried on the same pin (`retry`, default 3 attempts) before it fails. An Application that has synced the pin but stays `Degraded` for a minute does not wait for the timeout: the attempt fails then, as `stayed_degraded`. With pod diagnostics, a deploy whose pods running the new image digest stay in `CrashLoopBackOff`, or keep restarting after `OOMKilled`, for a minute does not wait either: the attempt fails as `crash_looping`. doorstep reads the Application (and, with pod diagnostics, the pods) to classify the failure:

| Class | Meaning | Retried |
| --- | --- | --- |
| `transient` | unschedulable pods, image pull errors, a lost node, eviction, Argo CD unable to reach the Git or Helm repository | yes |
| `unknown` | no clear signal | yes |
| `version` | the new version fails: crash loops on several nodes, failing sync hooks, bad image names, new pods that keep crashing during the sync, or a deploy that stays degraded with its new pods crash-looping or on two attempts | no |
| `configuration` | Application missing or forbidden, manual sync, non-Git source, or a promotion of an app named in [`promote.after`](promoted-apps.md#promote-in-order) that did not succeed | no |

A failed PostSync hook fails a deploy only through a `job` gate, and a failed sync whose resources still end `Synced` and `Healthy` counts as healthy. A `job` gate whose hook Argo CD never ran, because it reached the pin with no sync operation, fails as `configuration` and is not rolled back ([gates.md](gates.md#job)). Reverting a pin by hand fails its deployment (class `unknown`) without an automatic rollback. With [`gitops.pin_source_ref`](configuration.md#pinning-the-source-ref) that includes reverting only a source ref, or removing the remote entries, unless the deployment's own pin commit did not set the ref: it wrote none because the pin was already in place, or the option was turned on after it pinned.

How a deploy that stays degraded is classed depends on what doorstep can see. With pod diagnostics, pods running the new image digest that crash-loop make it `version` on that attempt, and pods with a transient cause (unschedulable, image pull errors, a lost node, eviction, or the previous version also unhealthy on the same node) make it `transient`, which is retried. Everything else counts as the Application alone: pods that run but never become ready, containers stuck creating, and crash loops in pods doorstep cannot match to the new digest (pods of other images, and every pod of a promoted app). From the Application alone, the first `stayed_degraded` attempt is `unknown` and retried, and a second one on the same pin is `version`, because a rollout can pass its progress deadline once and then recover. A `version` failure is not retried, so with `auto_rollback` it is rolled back at once. A rollback that stays degraded is always `unknown` and retried, since its version worked before.

How soon depends on what doorstep can see. With pod diagnostics, doorstep lists the pods of the new version every 15 seconds while it waits for a deploy's sync, once Argo CD has reached the pin: the first list reads each namespace of the Application's workloads, later ones select the new pods by their template hash label, listing the namespace in full again at least once a minute and when the Application's workloads change. A namespace doorstep may not list pods in (no RoleBinding to `doorstep-pods-reader`) is skipped for the rest of the attempt, with one warning: crash loops there are not detected early, and an app whose namespaces are all forbidden falls back to the Application rule below. A pod running the new digest that stays in `CrashLoopBackOff`, or keeps restarting after `OOMKilled`, for a minute ends the attempt as `crash_looping` (one past OOM kill on a container that runs again does not count), which is `version` unless the previous version is also unhealthy on the same node or other versions crashed there recently (then it is `transient` and retried). That is about 1 to 2 minutes from the sync to the rollback: the pod's first crashes, the minute and up to one poll. Pods that cannot pull their image, cannot be scheduled, are still creating or run without becoming ready do not end the attempt; doorstep waits for them as before. Rollbacks, and promoted apps, which have no digest, wait on the Application alone.

From the Application alone it depends on when Argo CD calls the Application `Degraded`. A Deployment whose new pods crash-loop stays `Progressing` until its `progressDeadlineSeconds` (default 600, ten minutes) runs out, and only then turns `Degraded`. With the defaults the first attempt therefore times out as `unknown`, and the next ends as `stayed_degraded` a minute after it starts; it takes two `stayed_degraded` attempts, about 14 to 15 minutes from the pin to the rollback. To fail sooner, set `progressDeadlineSeconds` on the app's Deployments well below `argocd.sync_timeout`, for example `180`, long enough for a normal rollout; a rollout that is slower once costs a retry. Argo CD marks crash-looping pods themselves as `Degraded` earlier, but only in its resource tree, which is served by the Argo CD API; doorstep holds no Argo CD token and reads only the Application.

A retry only waits: doorstep never syncs or deletes pods. Set `syncPolicy.retry` on Applications whose failed syncs should be retried. With the defaults, a deploy that never becomes healthy, and never stays degraded for a minute, fails after about 33 minutes.

An attempt that ends while Argo CD cannot reach the Git or Helm repository fails as `repository_unreachable`: the Application's `ComparisonError` (or an errored sync operation) says a repository could not be listed, fetched or downloaded because the connection timed out, there was no route, or DNS failed. The same applies when Argo CD reports a revision other than the pin and doorstep itself cannot reach GitHub to check whether it contains the pin. That is an outage between Argo CD and the repository, not a fault of the version, and a rollback would need the same repository. Such attempts do not count toward `retry.max_attempts`: doorstep keeps retrying, with the usual backoff up to `retry.max_backoff`, for as long as the outage lasts, so it neither rolls back nor blocks the version. Once Argo CD can compare again the deploy goes on, and any later failure has the full budget. A newer deployment waiting in the queue still ends the attempt (`newer_release_queued`, no rollback), `doorstep cancel` stops it, and with `retry.enabled: false` the deploy fails at once, also without a rollback. Errors that are not network failures, such as a rejected deploy key, a missing repository or a misspelt host name, are not counted as an outage.

The same outage during the after gates does not fail them either. `health`, `soak` and `job` stay pending with a message that the Application cannot be judged yet, whatever its health shows, and their timeouts count from the last evaluation that saw the outage, so the version is neither failed, rolled back nor blocked. A soak in progress starts again once Argo CD can compare the Application, so the deploy finishes up to one soak `duration` later. A `Degraded` reading needs its full minute again after the outage before it fails a gate. Each gate logs when it starts and stops waiting on the outage ([below](#following-a-deploy-in-the-logs)). `prometheus` and `external` gates do not read Argo CD and carry on as usual.

### Following a deploy in the logs

Each step of a deployment logs one line at `info`, carrying `app` and `deployment_id`, the deployment's id ([api.md](api.md#deployment-numbers)); the UI's `/deployments/<id>` opens its page:

| Message | When | Also carries |
| --- | --- | --- |
| `deployment claimed` | a replica picks up a queued deployment | `holder` |
| `deployment resumed` | a replica takes over a deployment another one held, after a restart, upgrade or lost lease; with several replicas, the first time each one picks it up (later switches log at `debug`) | `holder`, `previous_holder` (when known), `state` |
| `deployment started`, `deployment pinned; waiting for Argo CD`, `deployment synced and healthy; running after gates` | before gates passed, the pin is written, Argo CD reports the pin synced and healthy | `digest`, `pin_commit` |
| `gate started` | a gate's first check does not settle it, or a re-check sends a settled gate back to waiting | `gate`, `phase`, `message`, `timeout` and `deadline` when the gate has a timeout |
| `soak started` | the app is healthy and the soak clock starts, again after each degradation | `gate`, `deadline` (when the soak passes if the app stays healthy) |
| `gate waiting while Argo CD cannot reach the repository` | at `warn`: a gate that reads the Application starts waiting on an [outage](#deploys) between Argo CD and the repository | `gate`, `phase`, `message` (Argo CD's error) |
| `gate resumed after Argo CD could reach the repository again` | that gate sees the Application without the outage | `gate`, `phase`, `status` |
| `gate finished` | a gate passes, fails or is skipped | `gate`, `phase`, `verdict`, `message`, `duration` |
| `deployment succeeded` | the deployment finished | `digest` |

Waiting between these lines is quiet; `log.level: debug` also logs each poll.

A replica that lost a deployment's lease (a long pause, or a lost database connection) stops working on it and logs at `warn`: `queue lease lost; stopping` when the database refuses its next write for that deployment (with the deployment's `state` and an `error` naming the replica), or `queue lease lost; handler cancelled` when its heartbeat finds the lease gone first. It records nothing more for that deployment: the replica that took it over logs `deployment resumed` and carries on, or, if none has yet, the next claim resumes it.

### What the history keeps after the pod is gone

Logs go with the pod that wrote them, and doorstep upgrading itself replaces the pod that runs its own deploy. So the deployment's timeline (its page, `doorstep deployment <app> <number>` and `GET /apps/{app}/deployments/{number}`) also keeps the steps needed to explain a deploy afterwards, as `note` events from `doorstep` whose `data.step` says which kind:

| `step` | Recorded when | Message and `data` |
| --- | --- | --- |
| `takeover` | a replica resumes a deployment another one held, the first time it does (the same moments as `deployment resumed` at `info`) | who took over in which state, and whether the previous holder released it or its lease expired: `holder`, `previous_holder`, `state`, `lease_expired_at` when it expired |
| `argocd` | while syncing (and while a rollback waits for a replaced pin in `verifying`), at the first reading of the Application and each time its sync status, revision, whether the pin is reached, health, sync operation phase or the reason doorstep is still waiting changes; at most 20 per wait, then one note that later changes were not recorded | Argo CD's view and what doorstep waits for: `pin`, `sync`, `revision`, `reached`, `health`, `health_stale`, `operation_phase`, `operation_started_at`, `operation_finished_at`, `reconciled_at` (Argo CD's own times), `waiting` (a [sync reason](#troubleshooting)) and `detail` |
| `interrupted` | a step stops with an error and the deployment is retried after a backoff (a failed GitHub, registry or database call, for example); again only when the error differs from the previous one | `holder`, `error`, `retry_in_ms` |

Only the replica holding the deployment's lease records these, as with every other write. Messages, errors and Argo CD's details are cut to 500 characters. Reading the timeline from the bottom then shows, for example, that Argo CD reported the pin synced and healthy, that doorstep still waited because it could not reach GitHub to check the revision, and that a new pod took over when the old one's lease expired.

## Rolling back

```sh
doorstep rollback blog
doorstep rollback blog --to 4 --reason "checkout errors"
```

A rollback is a new deployment that re-pins an earlier digest, ahead of everything else in the queue. `--to` takes the target's number in the app, `4` or `#4`, as the app page and `doorstep deployments blog` show it; earlier releases took the deployment's id here, so scripts that passed an id must pass the number. A number the app does not have is refused with the app's range, and the output names the target with its id, `#4 (id 41)`. Without `--to` the target is the last succeeded deployment with a different, unblocked digest. With `gitops.pin_source_ref`, a different commit with the same digest also counts as a different version, since its manifests differ. It also:

- cancels the deployment it replaces if still running, and queued deploys of the same commit;
- **blocks** the replaced version so it is not deployed again automatically (only its commit when the target has the same digest);
- leaves newer queued deploys in place: they run after it. [Freeze the app](#freezing-deploys) to stop them.

Only one rollback per app runs at a time. Rolling back twice in a row skips blocked digests (with `gitops.pin_source_ref`, also deployments of blocked commits), so it lands on the version before both. `--to` refuses a blocked target the same way.

### Apps with several images

An app with [`images`](configuration.md#several-images-from-one-commit) rolls back to an earlier set: every image gets the digest it had then, in one commit. The target must have the same images as the app has now, or the rollback is refused with `not the images the app has now`; deploy the earlier commit instead.

Before you revert doorstep to a release that does not support `images`, let the app's unfinished deployments finish or cancel them, and take the app out of the configuration or give it one `image`. That release does not start with a key it does not know, and would deploy only the first image of a deployment that has not resolved its images yet.

### A rollback that Argo CD does not apply

An app with a [`job` gate](gates.md#job) has a PostSync hook, and Argo CD keeps a sync operation `Running` until every resource it synced is `Healthy` and the hook has finished. A resource that never becomes healthy without turning `Degraded`, such as a DaemonSet whose rollout never completes, leaves the operation running with no end. While it runs, Argo CD's auto-sync skips the Application, so it does not apply the rollback commit doorstep writes.

The symptom: `deploy.failed`, then the rollback deployment ends `rollback_failed` after its own `argocd.sync_timeout` (the [alert on `rollback_failed`](metrics.md) fires), while the Application stays on the bad revision with `operationState.phase` `Running`. Terminate the operation, after which auto-sync applies the rollback commit:

```sh
argocd app terminate-op <app>
```

Only if the `argocd` CLI is not available, remove the Application's `operation` field instead:

```sh
kubectl -n <argocd namespace> patch applications.argoproj.io <app> --type json -p '[{"op":"remove","path":"/operation"}]'
```

This skips Argo CD's orderly termination: `status.operationState` stays `Running` until the next sync overwrites it, and a running hook Job is not cleaned up.

Argo CD's `controller.sync.timeout.seconds` (in `argocd-cmd-params-cm`; the default `0` never times out) makes the stuck state heal itself: set it above the largest [`argocd.sync_timeout`](configuration.md) of any app and Argo CD ends the operation and applies the rollback. It does not prevent the `rollback_failed` alert, because Argo CD's timeout fires after doorstep's rollback has already waited its own `sync_timeout`. Restart the Argo CD application controller after changing the setting.

### Promoted apps

A [promoted app](configuration.md#promoted-apps) has no digest. Its version is the content of its `promote.paths`, without ignored files, so two deployments of different merges that change only ignored files run the same version. Rolling one back writes a forward `rollback(<app>)` commit to `deploy/<app>` carrying the target's tree; if the branch already carries that tree, no commit is written and the rollback waits for the commit it found, except for an app [synced by a check run](promoted-apps.md#apps-synced-by-a-check-run), whose rollback always writes a commit so that it gets a fresh apply. Without `--to`, the target is the last succeeded deployment with different content whose merge is not blocked. `auto_rollback` works as for image apps, and is skipped when the target runs the same content.

The rollback blocks a change rather than a commit: the files that differ between the target's content and the rolled-back content, each with its rolled-back content (or its deletion). The change itself is still on `main`, so a later merge that leaves all of those files as they were, such as a values change beside a rolled-back chart bump, is not promoted: intake keeps it tracked and does not queue it, and the app page lists the block with its files. A deploy queued before the block, or requested by hand, fails before promoting, naming the block and the files. A merge that changes any of them, such as a revert or a newer chart, promotes and is gated as usual. Open pull requests into `main` that touch the app's paths get a `doorstep/<app>/blocked` commit status saying, before the merge, whether a block would hold them ([promoted-apps.md](promoted-apps.md#pull-requests-and-blocks)). `doorstep block ntfy <sha>` blocks a merge's change the same way, against what `deploy/<app>` carries; it is refused when that merge has the content already running.

A promoted app with `promote.after` waits in its queue for the named apps' promotions of the same merge, shown as `waiting for <app> deployment #<n> to finish first (promote.after)`. If one of them fails or is cancelled, the waiting promotion fails before it writes anything, without a rollback; promote the named app, then deploy the dependent again ([promoted-apps.md](promoted-apps.md#promote-in-order)). Cancelling the waiting promotion itself works as for any queued deploy.

Blocks reach git as `Doorstep-Block: <owner/repo>@<sha>` trailers, naming the blocked merge, and `Doorstep-Unblock` when cleared, on the app's next promotion or rollback commit. A promoted app keeps running content that `main` differs from after a rollback, so the first time doorstep sees the app's `deploy/<app>` in a database (a new database, or a restore from before the app was onboarded), it rebuilds the app's blocks from that log, as `system:doorstep`, before tracking any merge for it, skipping merges Postgres already has a block for. History and rollback targets are not rebuilt. If doorstep cannot read the content when an automatic rollback runs, it still rolls back but blocks only the failing merge's commit; that block lives in Postgres only, does not reach git, and stops nothing once `main` moves on, so check the app and block the change by hand if needed.

### Automatic rollback

With `auto_rollback: true`, a deploy that fails after its pin (retries exhausted, a `version` failure, or a failed after gate) is rolled back to the last succeeded, unblocked digest, and the failed version is blocked. It does not happen when the target is the same version (the same digest, and with `gitops.pin_source_ref` the same commit), when no target exists, for a failed rollback (no loops), for after gates that failed as `configuration`, or across a release [flagged as not safely reversible](#releases-that-cannot-be-rolled-back-safely). The `deploy.failed` notification always says what was done or why not.

### Blocks

A block stops one version (digest or commit) from deploying automatically. Rollbacks block what they replace; you can block by hand:

```sh
doorstep block blog sha256:4f1c... --reason "leaks memory"
doorstep blocks blog
doorstep unblock blog sha256:4f1c...
```

Intake does not queue a blocked commit, and a deploy whose digest is blocked fails before pinning. Blocks never stop rollbacks. Unblocking deploys nothing; the next check event or poll queues the commit if it is still the green head. Blocks are recorded in Postgres and also written as `Doorstep-Block` trailers on the app's next pin commit, so git history alone shows what must not deploy.

Most blocks stop holding anything back on their own: once the branch moves past the blocked version, intake has nothing left to refuse. doorstep then shows the block as **retired**: an automatic deploy (one intake queued from a webhook or poll) that was queued after the block, and after the block last refused a commit or a deploy, has succeeded. Manual deploys and rollbacks do not retire a block, since they can run any commit. A retired block is still enforced: a deploy of the blocked version by hand still fails, and the version is still skipped as a rollback target. It is listed under a collapsed *Retired blocks* group on the app page and on Locks and blocks, `doorstep blocks` shows it as `retired by #<number>`, and it no longer counts in the navigation badge or the status sentence. If it refuses a commit or a deploy again, such as a merge that brings a rolled-back change back or a rebuild with the blocked digest, the block holds again. Unblock only a block that was a mistake; retired blocks need nothing.

## Freezing deploys

```sh
doorstep lock blog --reason "database maintenance" --for 2h
doorstep lock --global --reason "holiday freeze" --until 2027-01-02T09:00:00Z
doorstep locks
doorstep unlock blog
```

A freeze stops queued deploys of the app (or every app) from starting. Commits are still queued and run in order once it is released. Deploys already running finish, except that a deploy in `staging` finishes its staging run and then waits before the pin until the freeze is released ([staging.md](staging.md#freezes)); rollbacks are never frozen. The app page, `doorstep queue <app>` and the queued deployment's page name the freeze that holds the next deploy. Any deployer can release any freeze, and releasing it (or its expiry) usually starts the deploys it held within seconds rather than at their next check; one that was being checked at that moment waits for its next check. Held locks are announced again every `locks.reminder_interval`. For recurring freezes use a [`schedule` gate](gates.md#schedule) instead.

A freeze holds everything for a while; a block stops one version until cleared.

## Releases that cannot be rolled back safely

Rolling back across a release that migrated the database puts old code on a new schema, and rolling back a chart upgrade that changed CRDs or migrated an operator's state leaves that change in place. For apps with a `migrations` block, doorstep flags such releases as not safely reversible and makes rolling back across them a deliberate step. The flag shows as "not safely reversible" in the UI and as `migration` and `migration_reason` in the API and webhooks.

- **Detection.** A release is flagged when a file it changes since the previous deploy matches `migrations.paths`, when any commit since then carries a `Doorstep-Migration: true` line, or when one came from a merged pull request with one of `migrations.labels`. Set `paths` to where your migrations live so nobody has to remember the trailer or label. When the base commit is gone from GitHub or 300 or more files changed, the release is flagged; so is an app's first deploy with `paths`. Add `paths` while the app's queue is empty, so a queued deploy checked without them is not superseded unseen. Flags of earlier deploys that never reached the cluster carry forward. More than 50 commits since the last deploy are flagged without inspection. If GitHub cannot be read for a moment, the commit waits rather than deploy unflagged (`doorstep_migration_detection_failures_total`). The deployment's reason says which signal flagged it. For a [promoted app](promoted-apps.md#upgrades-that-cannot-be-rolled-back-safely), only changes under its `promote.paths` count.
- **Rolling back across a flagged release** fails with `migration_confirmation_required` until confirmed with `--confirm-migration-rollback` (or the confirmation page in the UI). Check first that the older version can run on what the flagged release changed, such as the migrated schema or the upgraded CRDs.
- **Automatic rollbacks** never cross a flagged release; a person decides.
- **Backups.** A [`backup` gate](gates.md#backup) takes one before a flagged release is pinned.

## Web UI

`/` counts deploys in flight, queued, failed in the last 24 hours and locked apps. Select a count to show the apps it includes, or select **Show all apps** to clear the filter. The failure filter includes apps that have since recovered. The list shows each app with what it runs, its in-flight deployment and current gate or what its next queued deploy is waiting on, its queue and lock; apps whose latest deployment failed in the last 24 hours come first, then in flight, queued, locked and the rest by name. `/apps/<app>` shows what runs, the deployment in flight and which step it is on, the queue (with what each queued deploy waits for), blocked versions and history (runs of consecutive skipped deployments fold into one row), with the deploy, rollback, lock and block forms in a side panel that drops below the history on phones. The rollback form rolls back to the last good version unless you pick another from the history page shown; "Roll back to this" on a history row preselects that one; `/apps/<app>/deployments/<number>` (the app's deployment `#<number>`; numbers count per app from 1, and the older `/deployments/<id>` links redirect there) shows what a queued deploy waits for, where a deployment is (queued, before gates, pinning, syncing, after gates, done; a deployment in `staging` shows as pinning) or where it stopped, each after gate with its message and, for soak and Prometheus gates, a progress bar (time healthy of the soak, good samples of those required), the staging gates, passed before gates on one line, sync attempts with their diagnosis, a newest-first timeline, and the summary, lineage and cancel form beside them; `/locks` (Locks and blocks) shows the global freeze with the queued deploys it holds, app locks and blocked versions across all apps, each with its release or unblock control, with [retired blocks](#blocks) folded under their own heading, and recent lock events, with forms for deployers to freeze all apps (reason, optional expiry), lock any configured app (reason, optional expiry) or block a version of it (a digest, or a full commit SHA for a promoted app) without opening its page, after which unlocking or unblocking from this page returns here; `/audit` filters the audit log by action and app; `/tokens` (admins) lists API tokens with when each was last used, creates new ones and revokes them. While a global lock is held, a strip under the header of every page says who froze deploys, why and until when. The Locks and blocks item in the navigation carries a count of active locks plus blocked versions that are not retired, and is left bare when none are active or the count cannot be read. Pages refresh every 5 seconds, except while a confirmation on the refreshing part of the page is open. Times show as relative and in UTC. Colours follow the device's light or dark setting. Everything works without JavaScript and by keyboard.

Deployments are named by what they change, so a rollback target can be chosen without looking commits up: the number (linked) and title of the pull request merged into the app's branch that made the commit, or the commit's subject for a direct push. doorstep records it when the deployment is queued, from what intake already reads from GitHub plus at most two small reads, so pages never call GitHub for it. A promoted app uses the merge on its source branch, and a rollback shows the change it returns to. The app page (running, in flight, queue, history, blocked versions and the rollback list), the deployment page heading, blocked versions on `/locks`, the overview and `doorstep deployments` show it; control and invisible formatting characters (such as bidirectional overrides) are dropped, so emoji joined with a zero-width joiner show as their separate emoji and text that relies on a zero-width non-joiner shows its letters joined, and long titles are cut to two lines on pages and 60 characters in the rollback list and the CLI table. Deployments queued before doorstep recorded this, or while GitHub could not be read, show only the commit.

## Upgrading Argo CD through doorstep

An Application that manages Argo CD's own install is an ordinary [promoted app](promoted-apps.md) ([ADR 0025](decisions/0025-promoted-apps-deploy-through-forward-only-branches.md)): merging the upgrade to the followed branch approves it, doorstep writes it to `deploy/argocd`, and Argo CD applies it to itself. Nothing is special-cased and no setting marks the app as self-managing. Recommended settings:

```yaml
apps:
  - name: argocd
    source:
      repo: example-user/homelab
    promote:
      paths: [kubernetes/bootstrap/argocd]
    argocd:
      application: argocd
      sync_timeout: 15m
    retry:
      max_attempts: 1
    auto_rollback: true
    gates:
      after:
        - type: health
        - type: soak
          duration: 10m
        - type: prometheus
          name: controller-up
          query: min(up{job="argocd-application-controller"})
          condition: "== 1"
          no_data: fail
```

- **While Argo CD restarts.** doorstep reads the Application through the Kubernetes API, not through Argo CD, so it keeps working. A restarting controller does not update the Application's status, so it still shows the old revision and the deployment keeps waiting with `not_observed`. It succeeds once the Application reports the new revision synced and healthy.
- **How long a failure takes to show.** `sync_timeout` is per attempt and a controller restart fits inside 15 minutes, so retrying a dead Argo CD only delays the alert: with `retry.max_attempts: 1` the deploy fails after 15 minutes, with `2` after about 31 (15 + 1 backoff + 15). The automatic rollback then waits its own `sync_timeout` before it can end as `rollback_failed`.
- **What the soak sees.** doorstep reads the Application, and only the application controller writes its status. A controller that is crash-looping stops updating it, so the Application stays `Healthy` and the soak passes. The soak catches a broken version only while the controller is alive enough to report it, for example a degraded server or repo-server Deployment. Use the `prometheus` gate for the controller itself; the `job` label depends on how your ServiceMonitor is set up, and `no_data: fail` turns a missing series into a failure instead of waiting for the timeout. `min()` keeps one value when the controller runs as several replicas.
- **Rollback.** A rollback of a promoted app is a forward commit to `deploy/argocd` carrying the content of the last good version, and `auto_rollback` applies as for image apps; [promoted-apps.md](promoted-apps.md) and [configuration.md](configuration.md#promoted-apps) describe it. Because the rollback is a git write that Argo CD must apply, a broken Argo CD can also fail its own rollback, which is repaired by hand as below.
- **When the upgrade is broken.** With `auto_rollback`, doorstep writes the rollback to `deploy/argocd` like any other. If Argo CD can still sync, it applies the previous version. If it cannot, the write does no harm: nothing is applied. It leaves `deploy/argocd` at the last good content only when a rollback was written, which it is not when `auto_rollback` is off, no target exists, the target is the same version, or the failure came before the pin was written.
- **A failed rollback of this app means act now.** You get `deploy.failed` and then a failed rollback (`rollback_failed` in [metrics](metrics.md)). The alert in metrics.md that matches `failed|rollback_failed` fires first; this one is narrower:

```promql
sum by (app) (max_over_time(doorstep_deployment_duration_seconds_count{app="argocd",outcome="rollback_failed"}[1h])) > 0
```

While Argo CD is down, other apps still start deploying, write their branches, time out and, with `auto_rollback`, fail and block versions that were fine.

### Repairing a broken Argo CD

1. [Freeze deploys globally](#freezing-deploys): `doorstep lock --global --reason "argo cd repair"`. Release it with `doorstep unlock --global` once Argo CD is healthy.
2. Look at what is wrong: `kubectl -n argocd get pods` and the logs of the failing pod.
3. Fetch `deploy/argocd` (not `main`) and look at its head: `git fetch origin deploy/argocd && git log -1 --format='%s%n%(trailers)' FETCH_HEAD`. Then follow the first case that fits. A revert on `main` is not one of them: the freeze holds every promotion, so it would never reach `deploy/argocd`. Rollbacks are never frozen.
   - The subject is `rollback(argocd)` with a `Doorstep-App-Commit` trailer naming the last good `main` commit: the branch holds the last good content. Check out `FETCH_HEAD`.
   - The subject is `promote(argocd)` naming the broken commit: no rollback was written. Run `doorstep rollback argocd`. It needs `--confirm-migration-rollback` only when the rollback crosses a release flagged as not safely reversible; without the flag it answers `migration_confirmation_required` and writes nothing. Wait for the `rollback(argocd)` commit to reach the head of `deploy/argocd`, for as long as `argocd.sync_timeout` plus a few minutes, re-running the fetch, since rendering earlier renders the broken version again. Then check out `FETCH_HEAD`.
   - `doorstep rollback argocd` is refused or writes nothing, because no earlier successful, unblocked deployment exists (a first upgrade, for example) or the target is the same version; or the rollback deployment failed before it pinned, or the commit has not appeared by then (`doorstep deployment argocd <number>` says why). Write a forward commit to `deploy/argocd` restoring the earlier tree ([ADR 0025](decisions/0025-promoted-apps-deploy-through-forward-only-branches.md)): check out the last good `main` commit's version of the app's promoted paths onto the branch and commit. Or skip the branch and render that last good `main` commit's content in step 4. Check out the commit you chose.

   If Argo CD can sync, it applies the rollback or forward commit and you can skip to step 5.
4. If Argo CD cannot apply the rollback, render the previous pin by hand: from that checkout, render the app with the release name and namespace the Application uses (`helm.releaseName`, destination namespace) and apply it server-side. `--force-conflicts` is needed because Argo CD owns the fields that differ between the broken and the good version:

   ```sh
   helm dependency build kubernetes/bootstrap/argocd >/dev/null   # needs registry access
   helm template argocd kubernetes/bootstrap/argocd --namespace argocd --no-hooks \
     | kubectl apply --server-side --force-conflicts --field-manager=doorstep-repair -f -
   ```

   For a kustomize install, replace the render with `kubectl kustomize kubernetes/bootstrap/argocd`. Nothing is pruned: resources the broken version added stay until Argo CD syncs again.
5. Let Argo CD converge: it syncs the Application to the same content and reports synced and healthy. Then release the freeze.

A rollback blocks the failed upgrade ([Blocks](#blocks)): it holds until a merge changes one of the files the upgrade changed, for example the chart version in `Chart.yaml`, so a merge that leaves them untouched, such as a `values.yaml` tweak, stays held back. List the block with `doorstep blocks argocd` and clear it with `doorstep unblock argocd <commit sha>` if you decide the upgrade is fine after all.

Staging cannot cover this: Argo CD's install is cluster-scoped, so a staging copy of the app never exercises it. Read the upgrade notes and rely on the gates instead.

## GitHub rate limit

GitHub allows a GitHub App installation 5,000 requests an hour (more on GitHub Enterprise Cloud). doorstep reads GitHub per repository, not per app, so the cost of polling stays flat as apps are added:

- Each poll (`intake.poll_interval`) reads the head of each followed branch once, and the `deploy/` branches of a GitOps repository in one request; every promoted app of that repository shares them. The once-a-minute onboarding round of promoted apps does the same, and lists the repository's open pull requests once.
- Repeated reads are conditional: GitHub answers `304 Not Modified` when nothing changed, and those answers do not count against the limit. A quiet installation polling every minute uses almost none of it, whatever the number of apps; each merge, check run or pull request costs a few requests when it happens.
- When GitHub answers with its rate limit (`403` or `429` with no requests left, or a `Retry-After`), doorstep stops sending requests to that installation until the limit resets, logs `github rate limit reached; holding requests to the installation until it resets` once, and every read or write in between fails at once as transient. Deployments retry until their stage's deadline, and polling resumes by itself after the reset. A secondary limit without a `Retry-After` pauses requests for a minute.

Watch `doorstep_github_rate_limit_remaining` ([metrics.md](metrics.md)). If it runs low, configure the GitHub webhook so polling only backs it up, lengthen `intake.poll_interval`, or move apps to an App installation of their own.

## Troubleshooting

| Symptom | Cause and fix |
| --- | --- |
| `waiting for database` at startup, then `open database: ... gave up after` | Postgres was unreachable or still starting for 60 seconds. Check that it is running and that its Service and NetworkPolicy let doorstep reach it; the pod restarts and tries again. |
| A merge does not deploy | Check its CI against `required_checks`; a red head blocks everything until a green commit follows. Check for a freeze, a block, or a `skipped` deployment in the app's history, whose reason says what changed. To deploy it anyway, `doorstep deploy <app> <sha>`. |
| Deploy waits in `resolving`, then fails after 15 minutes | The image `<repository>:<full sha>` is not in the registry yet, or credentials are wrong. Try `doorstep image resolve`. |
| `ErrPinNotFound` | No `images` entry named `pin.kustomize.image` (for an app with several images, of any of them), or nothing at `pin.yaml.path`. Add it, even as `digest: ""`. With `gitops.pin_source_ref`, also no remote entry of `source.repo` with a `?ref=` in `resources` or `components`. |
| `ErrUnsupportedYAML` | The pinned value is a block scalar, anchor, null or multi-line. Make it a single-line string. |
| `ErrBranchProtected` | Add the GitHub App to the GitOps branch's bypass list, or use `deploy.mode: pull_request`. |
| `ErrMergeTimeout` | The pin pull request was not mergeable in 30 minutes: check required checks and reviews on the GitOps repository. A merge already sent when the 30 minutes run out is waited for, so a pin that landed is never reported as this error. |
| `pin pull request was merged into another branch` | Someone changed the base of the pin pull request while doorstep was merging it, so the pin, and possibly other changes already on `gitops.branch`, are on the branch the reason names. A deployment that was cancelled after doorstep asked for the merge stays `cancelled` and sends `deploy.failed` once with this reason, or with the one below when the outcome could not be read. Revert the named commit there, or if it is a [promoted app](promoted-apps.md)'s `deploy/<app>`, run `doorstep deploy <app> <sha>` with the commit that should run. Then deploy this app again, and find who changed the base in the pull request's timeline. If you changed `gitops.branch` in the configuration while the deployment was running, nobody changed the base: the pin is where the old configuration put it, so revert nothing and deploy the app again. |
| `pin pull request contains changes doorstep did not write` | Someone edited the pin pull request, its branch or its base. Look at what they did, close it and deploy again. |
| `the base of a pull request from the pin branch was changed` | doorstep found a pull request from this deployment's branch whose base someone changed, for example after a restart. Look at its timeline. If it was this deployment's pin and it is open, close it and deploy again; if it was merged, check what it brought to that branch before you revert anything, because another doorstep installation that shares the repository can use the same branch name. |
| Deployment fails with `the pin may already be live, because the outcome of its merge could not be read` | doorstep asked GitHub to merge the pin and then could not read the pull request until the pin timeout (45 minutes). It rolls nothing back and leaves the pull request alone. Open the pull request the reason names: if it was merged into `gitops.branch`, the version is live or about to be; if it is open, close it; if it was merged elsewhere, see the row above on another branch. A later deploy works either way. |
| `the pin pull request of this deployment could not be looked up, so it was left alone` | A deployment stopped while doorstep could not read its own database, so it did not close the pin pull request. Open the pull requests from its `doorstep/<app>-<deployment id>` branch: close one that is open; for one that was merged, see the rows above. |
| Sync waits with `repository_unreachable` | Argo CD cannot reach the Git or Helm repository (the message has its error, such as `failed to list refs: dial tcp ...: connect: connection timed out`). The deploy keeps retrying without using up its attempts and goes on once the repository is reachable; check the network, DNS and the repository host. To give up instead, `doorstep cancel <app> <number>`. |
| After gates pending with `cannot be judged yet` | The same outage while verifying. The gates wait, the soak restarts after it and nothing times out meanwhile; fix the route to the repository, or `doorstep cancel <app> <number>` to give up without a rollback. |
| Sync times out with `not_observed` | Argo CD has not seen the pin: configure its GitHub webhook, or check it tracks the same repository, branch and path. |
| Sync fails with `stayed_degraded` | Argo CD synced the pin and reported the Application `Degraded` for a minute. The reason names the first unhealthy resource; look at its pods with `kubectl describe` and `kubectl logs --previous`. |
| Sync fails with `check_run_failed` | An app synced by a check run: the newest apply run on the promotion commit concluded `failure` or `timed_out`. The reason links the run; read its log. The failure is `version`, so `auto_rollback` applies unless the release is flagged ([promoted-apps.md](promoted-apps.md#how-a-promotion-is-judged)). |
| Sync fails with `no_check_run` | An app synced by a check run: no apply run on the promotion commit completed within `promote.sync.timeout`, or the newest was cancelled or skipped. Check that the trigger workflow is on the deploy branch, that `promote.sync.check` is the run's full name (`<caller job> / <called job>`), that the run started, and why it cancelled itself. The deployment is `transient` and is never rolled back; deploy again once the workflow runs. |
| Sync fails with `crash_looping` | A pod running the new digest stayed in `CrashLoopBackOff`, or kept restarting after `OOMKilled`, for a minute. The reason names the pod, its node and the container's exit code; read its logs with `kubectl logs --previous`. |
| A rollback ends `rollback_failed` and the app stays on the bad revision, and the Application's `operationState.phase` is `Running` | A sync with a PostSync hook never finished because a resource never became `Healthy`, and Argo CD does not auto-sync while an operation runs; the rollback ended `rollback_failed`. Run `argocd app terminate-op <app>`; auto-sync then applies the rollback. Setting Argo CD's `controller.sync.timeout.seconds` above the largest `argocd.sync_timeout` lets it recover by itself ([details](#a-rollback-that-argo-cd-does-not-apply)). |
| Job gate fails with `without a sync operation` | The deploy changed only an Argo CD hook, or nothing Argo CD compares, so Argo CD marked the pin synced without syncing and the PostSync Job did not run. The deployment fails as `configuration` and stays pinned, without an automatic rollback. Sync the Application in Argo CD so the Job runs, then `doorstep deploy <app> <sha>` the same commit to judge it; ship new hooks with a change to a synced resource ([gates.md](gates.md#job)). |
| `untracked_revision` | The Application's source is not the Git repository in `gitops.repo` (for example a Helm chart). |
| A promotion stays queued with `waiting for <app> deployment #<n> to finish first (promote.after)` | The app's `promote.after` names `<app>`, whose promotion of the same merge is still queued or running. It goes ahead once that one succeeds. If that one is frozen or held by a gate, the dependent waits too; cancel the dependent with `doorstep cancel` to stop waiting. |
| A promotion stays queued with `waiting for <app> to queue its promotion of <sha>` | The named app's promotion of the merge is not queued yet: its required checks are pending or failing, or a block holds it. After `promote.after_timeout` the dependent fails as `configuration`. |
| A promotion fails with `... so this promotion did not start (promote.after)` or `did not queue its promotion of ... (promote.after)` | The named app's promotion of the same merge failed, was cancelled or was never queued, so the dependent did not start; nothing was written and nothing is rolled back. Fix and promote the named app, then `doorstep deploy <app> <sha>` the dependent. |
| `out_of_sync`, class `configuration` | Automated sync is off; sync by hand or enable it. |
| `kube api: 403 Forbidden` | The ServiceAccount cannot read Applications in that namespace ([install.md](install.md#argo-cd-access)). |
| `reading migration flags failed; not enqueued` | The GitHub App lacks *Pull requests: read*, or GitHub is down. Deploys of that app wait until it can read. |
| `cannot mirror gates to github`, `cannot report deployments to github` | The App lacks *Commit statuses* or *Deployments* write, or the repository is not selected. Deploys continue; fix it or set `source.statuses` / `source.deployments` to `false`. Gate statuses refused before the fix are not posted again: a running deployment's gates are posted at their next change, and later deployments post as usual. |
| A commit lacks a deployment's `doorstep/` gate statuses, or shows one as pending after the deployment ended | GitHub was unreachable when doorstep posted them. doorstep posts them within 5 minutes of GitHub answering again, for deployments that ended in the last 7 days ([gates.md](gates.md)); a status GitHub refused for lack of access, or of an older deployment, stays as it is. Read the deployment's gates and events with `doorstep deployment <app> <number>` (or `doorstep deployment --id <id>`) or on its page; they are authoritative. |
| `403` from GitHub after adding a permission | Each installation owner must accept new App permissions under **Settings → GitHub Apps**. |
| `github rate limit reached` in the logs, or errors wrapping `github rate limit reached` | The installation used up its GitHub rate limit; doorstep waits for the reset and then carries on ([GitHub rate limit](#github-rate-limit)). |
| `github app is not installed for the repository`, `installation is suspended` | Install the App on that account or add the repository to its selection; unsuspend it. |
| A monorepo commit never goes green | More than 1,000 check results is an error; list `required_checks` so only those are read. |
| Webhook deliveries get `404` | No webhook secret is configured; set one or deactivate the webhook. |
| Webhook deliveries fail with `401` | The webhook secret differs from the App's, or doorstep was not restarted after rotating it. The poller still picks up commits. |
| `github api: 401` mentioning `Expiration time` | The host clock is off by more than a minute; run NTP. |
| An Argo CD upgrade fails and its rollback fails too | Argo CD cannot apply the rollback. Follow [Repairing a broken Argo CD](#repairing-a-broken-argo-cd). |
