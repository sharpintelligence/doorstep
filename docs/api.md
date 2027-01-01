# HTTP API

JSON under `/api/v1` on the main listener, authenticated with `Authorization: Bearer <token>` ([install.md](install.md#sign-in-and-tokens)) or a UI session. The CLI calls the same endpoints.

| Endpoint | Role | Does |
| --- | --- | --- |
| `GET /apps/{app}/deployments` | `viewer` | history, newest first |
| `GET /apps/{app}/deployments/{number}` | `viewer` | one deployment with events, gate results, rollbacks and retries |
| `GET /deployments/{id}` | `viewer` | the same, by the deployment's `id` |
| `GET /apps/{app}/queue` | `viewer` | unfinished deployments in run order |
| `GET /locks` | `viewer` | live freezes |
| `GET /apps/{app}/blocks` | `viewer` | active blocks |
| `GET /apps/{app}/pending` | `viewer` | what a [promoted app](promoted-apps.md) would promote next |
| `POST /apps/{app}/deployments` | `deployer` | queue a deploy: `{"commit_sha": "...", "urgent": true, "reason": "..."}` |
| `POST /apps/{app}/deployments/{number}/cancel`, `POST /deployments/{id}/cancel` | `deployer` | cancel: `{"reason": "..."}` |
| `POST /apps/{app}/rollback` | `deployer` | roll back: `{"to_deployment_number": 4, "to_deployment_id": 41, "to_digest": "...", "reason": "...", "confirm_migration_rollback": true}`, all optional and at most one target; promoted apps take no `to_digest` |
| `POST /apps/{app}/blocks` | `deployer` | block: `{"digest": "...", "commit_sha": "...", "reason": "..."}`; a promoted app takes `commit_sha` only |
| `DELETE /apps/{app}/blocks/{digest-or-sha}` | `deployer` | unblock |
| `POST /apps/{app}/lock`, `POST /lock` | `deployer` | freeze an app or everything: `{"reason": "...", "expires_in": "2h"}` or `expires_at` |
| `DELETE /apps/{app}/lock`, `DELETE /lock` | `deployer` | release a freeze |
| `POST /apps/{app}/commits/{sha}/gates/{gate}` | `reporter` | report an [external gate](gates.md#external) by commit |
| `POST /deployments/{id}/gates/{gate}` | `reporter` | report an external gate by deployment |
| `POST /repos/{owner}/{repo}/pulls/{number}/merge` | an [approver](#delegated-merge) | merge a pull request into a promoted app's source branch or a listed repository |

Behaviour behind each action is in [operating.md](operating.md). A manual deploy must name a commit reachable from the app's branch; merging stays the approval, by a person or an [approver](#delegated-merge). Repeating a deploy of a commit already queued returns that deployment with `"created": false`. A created deploy or rollback answers with `Location` set to its `/apps/{app}/deployments/{number}` path. A rollback answers with the new `deployment`, the `rolled_back` one, the `to` deployment whose version it restores, `block`, `cancelled` and `cancelled_numbers`, and `migrations`.

## Deployment numbers

Every deployment has a `number`, counted from 1 per app in the order deployments were created: an app's first deployment is #1. The web UI, the CLI, notifications and GitHub show it as `#<number>`. Each deployment also has an `id`, unique across all apps, which doorstep uses internally and writes into `Doorstep-Deployment` trailers, pull request branch names and staging environment names. Either names a deployment in the API: `/apps/{app}/deployments/{number}` or `/deployments/{id}`. For an app deployed to more than one environment, `GET /apps/{app}/deployments`, `GET /apps/{app}/deployments/{number}` and `POST /apps/{app}/deployments/{number}/cancel` take `environment`; without it they look in the default one. The two by-number routes answer `400` to any other query parameter, as do `GET /deployments/{id}` and `GET /apps/{app}/pending`, which take none. Every other route ignores query parameters; an app's blocks, lock, deploy and rollback routes act on its default environment.

## History filters

`GET /apps/{app}/deployments` takes `environment`, `state`, `kind`, `commit`, `digest` (which deployment shipped this digest? For a deployment of several images, the digest of the set or of one of them; a rollback's `to_digest` takes only the digest of the set), `limit` (1 to 200, default 50) and `cursor` (the previous page's `next_cursor`). Unknown or invalid parameters are `400`.

A deployment has `id`, `number`, `app`, `environment`, `kind` (`deploy` or `rollback`), `state`, `trigger` (`source`, `requested_by`), `commit`, `change` (what the deployment changes: the commit's first line as `subject`, and `pull_number` and `pull_title` of the pull request merged into the app's branch that made it; omitted when it was not recorded), `image` (`repository`, `tag`, `digest`, `previous_digest`), `images` (only for a deployment of several images: each one's `repository`, `digest`, `previous_digest` and `tag`, the commit it was built from; `image` then has no repository or tag, and its digests identify the whole set and exist in no registry), `content_version` (for a promoted app, a hash of the content of its paths), `gitops.commit_sha` (the pin or promotion commit), `argocd.revision`, `failure_reason`, `migration` and `migration_reason` (a release flagged as not safely reversible, and why), `skip_reason` (why a `skipped` deployment did not deploy), links (`parent_id` for retries, `rollback_of_id`, `superseded_by_id`, each with its `parent_number`, `rollback_of_number` or `superseded_by_number`) and timestamps. Empty fields are omitted; ignore unknown ones.

A block has `id`, `digest` and/or `commit`, `reason`, `created_by`, the `deployment_id` and `rollback_id` that created it (and `rollback_number`), `recorded_in_git`, `retired` with, when true, `retired_at` and `retired_by_number`, the succeeded automatic deploy that retired it ([operating.md](operating.md#blocks)), and, for a promoted app, `files`: each file of the blocked change with its blocked `blob`, or `deleted`. Such a block holds back a merge while every one of those files still has that content.

## Queue entries

`GET /apps/{app}/queue` returns `app`, `depth` (entries not in flight) and `entries` in run order, each with `position`, `deployment_id`, `deployment_number`, `environment`, `kind`, `state`, `priority`, `commit_sha`, `source`, `requested_by`, `enqueued_at`, `available_at`, `attempts`, `in_flight` and `lease_expires_at`. When nothing of the app is in flight, the entry next in line has `waiting_for` if something holds it, with a `reason`, a readable `message` and the fields of that reason. Only the first reason that applies is given, in this order:

| `reason` | Held by | Fields |
| --- | --- | --- |
| `app_locked` | a [freeze](operating.md#freezing-deploys) of the app | `app`, `owner`, `lock_reason`, `expires_at` |
| `global_freeze` | a global freeze | `owner`, `lock_reason`, `expires_at` |
| `gate_pending` | a pending `before` [gate](gates.md), checked again at `retry_at` | `gate`, `gate_message`, `retry_at` |
| `shared_argocd_application` | another app's deployment sharing its [Argo CD Application](configuration.md#apps-that-share-an-application) | `app`, `deployment_id`, `deployment_number`, `argocd_application` |
| `promote_after` | a promotion of the same merge by an app named in [`promote.after`](promoted-apps.md#promote-in-order): its deployment, or, while it is not queued yet, the app and `commit_sha` with the `timeout_at` when the wait gives up | `app`, `deployment_id`, `deployment_number`, `commit_sha`, `timeout_at` |

When an app freeze and a global freeze both hold it, the one that lasts longer is named: one without an expiry, otherwise the later `expires_at`. Rollbacks are never frozen. Empty fields are omitted.

```json
{"reason": "shared_argocd_application", "app": "grafana", "deployment_id": 41, "deployment_number": 6, "argocd_application": "argocd/monitoring", "message": "waiting for grafana deployment #6, which shares Argo CD Application argocd/monitoring"}
{"reason": "app_locked", "app": "blog", "owner": "user:alice", "lock_reason": "database maintenance", "expires_at": "2026-12-05T14:00:00Z", "message": "waiting for the lock on blog held by user:alice: database maintenance, until 2026-12-05T14:00:00Z"}
{"reason": "gate_pending", "gate": "window", "gate_message": "outside the deploy window", "retry_at": "2026-12-05T12:01:00Z", "message": "waiting for before gate window: outside the deploy window, retried at 2026-12-05T12:01:00Z"}
{"reason": "promote_after", "app": "controller", "deployment_id": 57, "deployment_number": 12, "commit_sha": "...", "message": "waiting for controller deployment #12 to finish first (promote.after)"}
```

The deployment of that queued entry has the same `waiting_for` next to `deployment`. If doorstep cannot work out the reason, the queue and the deployment are returned without it.

## Promoted apps

`GET /apps/{app}/pending` lists the files under `promote.paths` that differ between the `main` commit `deploy/<app>` carries and the head of `main`, leaving out [ignored files](configuration.md#commits-that-change-nothing-deployable):

```json
{"app": "ntfy", "deploy_branch": "deploy/ntfy", "deploy_head": "...", "carries": {"repository": "example-user/homelab", "sha": "..."}, "main_branch": "main", "main_head": "...", "files": ["kubernetes/apps/ntfy/app.yaml"], "truncated": false}
```

`files` is empty when nothing is pending, and lists at most 100 files; `truncated` is `true` when more may differ than are listed. `deploy_head` and `carries` are omitted while `deploy/<app>` does not exist, and `carries` also when its head is someone else's commit that is not on `main`. The answer is cached for 30 seconds, and when GitHub cannot be read the last answer is returned. An app that is not promoted is `404`; when GitHub cannot be read and there is no earlier answer it is `503` `unavailable`.

A promoted app's deployment has `pull_request` (`number`, `url`) next to `deployment`: the pull request merged into `main` that made its commit. It is omitted when the commit came from a direct push, or when GitHub cannot be read.

## Delegated merge

`POST /repos/{owner}/{repo}/pulls/{number}/merge` squash-merges a pull request into the `source.branch` of a [promoted app](promoted-apps.md#merge-through-an-approver), or into the branch of an entry in [`delegated_merge.repositories`](configuration.md#delegated_mergerepositories), at exactly one head commit, onto exactly one commit of that branch. It answers `404` unless [`delegated_merge`](configuration.md#delegated_merge) is configured. The caller is an API token in `delegated_merge.approvers` with the role `viewer`; any other caller or role is `403`.

```json
{"head_sha": "0123456789abcdef0123456789abcdef01234567", "base_sha": "89abcdef0123456789abcdef0123456789abcdef", "reason": "patch release, changelog reviewed", "policy_version": "2026.1", "evidence_url": "https://reviews.example.com/runs/42", "migration": false}
```

| Field | Required | Rule |
| --- | --- | --- |
| `head_sha` | yes | the commit that was reviewed, 40 lowercase hex characters |
| `base_sha` | yes | the commit of the base branch that the pull request was reviewed against, 40 lowercase hex characters: the branch's own head, not the merge base and not `base.sha` of GitHub's pull request, which can be out of date |
| `reason` | yes | one line of printable text, up to 500 characters, without square brackets, and without an issue number or link in the same text as a form of `close`, `fix` or `resolve` |
| `policy_version` | yes | the approver's own policy version, up to 100 letters, digits and `._:@/+-`; not an issue number such as `GH-12` together with `close`, `fix` or `resolve` |
| `evidence_url` | yes | an `https` link, up to 500 characters, without user information or square brackets, and without an issue number such as `#12` together with `close`, `fix` or `resolve` |
| `migration` | no | `true` adds `Doorstep-Migration: true` to the merge commit; it is also added when the pull request's title, description or a commit carries it, and `false` does not remove it |

`200` means the pull request is merged at `head_sha` into the branch that was checked, and onto `base_sha` unless someone else merged it:

```json
{"repository": "example-user/homelab", "pull_request": 42, "head_sha": "0123456789abcdef0123456789abcdef01234567", "merge_commit_sha": "...", "merged_onto_sha": "89abcdef0123456789abcdef0123456789abcdef", "already_merged": false, "migration": false}
```

Sending the same request again is safe: a pull request already merged at `head_sha` is `200` with `"already_merged": true`, also when someone else merged it. `merged_onto_sha` is the first parent of the merge commit. For a merge by doorstep that is the commit of the base branch it went onto. After somebody else's merge it can be another commit than `base_sha`; if they rebased several commits, it is the last but one of those and not a commit the base branch had. `migration` says whether the merge commit carries the migration trailer, so it can be `true` although the request did not ask for it, and after a person's merge it can be `false` although the request asked for it.

A refusal has one of these codes. Nothing was merged, with three exceptions: `merged_into_wrong_base`, `merged_onto_moved_base`, and a `503` whose message says that the merge was not answered or not verified, which the same request settles.

| Status | Code | Why |
| --- | --- | --- |
| 400 | `invalid_request` | a field is missing or breaks its rule |
| 403 | `forbidden` | the caller is not an approver, has a role other than `viewer`, or was revoked during the request |
| 404 | `not_found` | no promoted app has this source repository and `delegated_merge.repositories` does not name it, or it has no such pull request |
| 409 | `pull_request_closed`, `pull_request_draft`, `pull_request_from_fork` | the pull request's state |
| 409 | `wrong_base` | it merges into neither the `source.branch` of a promoted app nor the `branch` of an entry |
| 409 | `head_moved` | its head is not `head_sha`; review the new head |
| 409 | `base_moved` | the base branch is not at `base_sha`; the pull request is not merged as far as GitHub shows. Review it against the new commit. If an earlier request for it is still without an answer, repeat that one first: GitHub can show a merge a moment late |
| 409 | `author_not_allowed` | its author is not in `delegated_merge.authors`, or not in the `authors` of every entry that covers a file it changes |
| 409 | `commit_author_mismatch`, `commit_not_verified` | a commit is not by the author, or has no signature GitHub verified |
| 409 | `pushed_by_other` | someone other than the author updated its branch |
| 409 | `path_not_promoted`, `path_protected` | a changed file, or a renamed file's old name, is outside every `promote.paths` and every entry's `paths`, or matches a never-merge path, or is the file an image app is pinned in |
| 409 | `incomplete_change` | the change cannot be read in full: 300 or more files, more than 100 commits, no change, or no complete push history |
| 409 | `checks_pending`, `checks_failed` | a required check is missing or running, or failed, on `head_sha` |
| 409 | `checks_not_configured` | an app it changes has no `source.required_checks` |
| 409 | `migration_not_tracked` | the change is flagged as a migration, by the request or the pull request, and an app it changes does not read the trailer (`migrations`), or no app deploys what it changes |
| 409 | `not_mergeable` | it conflicts with the base branch, or GitHub refused it while its branch is behind, where it requires up-to-date branches |
| 409 | `merge_rejected` | GitHub refused the merge for a reason that repeating does not change, for example branch protection or squash merging turned off |
| 409 | `app_not_installed` | doorstep's GitHub App is not installed on the repository, or its installation is suspended |
| 409 | `workflows_not_permitted` | GitHub refused the merge because it writes a file under `.github/workflows` and the GitHub App lacks the [*Workflows* permission](github-app.md#workflow-files). A person has to merge it |
| 409 | `merged_into_wrong_base` | **merged, but into another branch**: the pull request was retargeted during the merge. Do not retry; a person has to [undo it](promoted-apps.md#a-merge-into-the-wrong-branch) |
| 409 | `merged_onto_moved_base` | **merged, but onto another commit** of the right branch than `base_sha`, which moved [in the last moment](promoted-apps.md#a-base-branch-that-moves-during-the-merge). Do not retry; review what the branch gained in between |
| 503 | `unavailable` | GitHub could not be read, is still computing the merge, or did not merge for a reason that may pass, such as a base branch that has just changed; retry after `Retry-After` |

Every request with a valid token is in the audit log as `merge.request`, refusals included, and a merge that was attempted also as `merge.result`. If the answer was a `503` after the merge was sent, doorstep finds out what happened by itself within a few minutes, records it and sends `merge.misplaced` if the merge went into [another branch](promoted-apps.md#a-merge-into-the-wrong-branch) or [onto another commit](promoted-apps.md#a-base-branch-that-moves-during-the-merge). The caller learns it from the same request.

## Errors

```json
{"error": {"code": "rollback_in_progress", "message": "..."}}
```

A request whose token or session is not accepted does not get as far as the API. Its body is flat, so tell these answers by the status: `401` `{"error": "unauthenticated"}` for a missing, unknown, expired or revoked token, `403` `{"error": "forbidden"}`, and `503` `{"error": "unavailable"}` if the database cannot be asked about it.

| Status | Codes |
| --- | --- |
| 400 | `invalid_request` |
| 401, 403 | `unauthorized`, `forbidden` (role too low, not in a gate's `reporters`, or not an [approver](#delegated-merge)) |
| 404 | `not_found` |
| 405 | `method_not_allowed` (the `Allow` header lists the methods the path takes) |
| 409 | `locked`, `blocked`, `no_rollback_target`, `rollback_in_progress`, `migration_confirmation_required`, `commit_not_on_branch`, `not_cancellable`, `deployment_finished`, `gate_not_external`, `gate_not_applicable`, `gate_not_ready`, `gate_decided`, and the codes of a [delegated merge](#delegated-merge) |
| 413 | `invalid_request` (the request body is too large) |
| 415 | `unsupported_media_type` (send `Content-Type: application/json`) |
| 500 | `internal` |
| 503 | `contended`, `unavailable`: retry after `Retry-After` |

Conflicts carry the object in the way, such as `lock`, `block` or `deployment`.
