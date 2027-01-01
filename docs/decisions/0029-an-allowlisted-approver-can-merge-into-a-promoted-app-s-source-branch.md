# 0029: An allowlisted approver can merge a listed author's pull request

- Status: Accepted
- Date: 2026-12-31

## Context

A merge to a [promoted app](../promoted-apps.md)'s `source.branch` approves the change, and doorstep then decides when it reaches the cluster ([ADR 0001](0001-go-and-core-design.md), [ADR 0025](0025-promoted-apps-deploy-through-forward-only-branches.md)). Most of those merges are dependency updates that a bot proposes, each waiting for a person. An external reviewer can judge many of them, but it has no safe way to merge. GitHub's auto-merge and branch protection are not available for private repositories on a free plan, and a credential with write access to the repository could change anything in it.

The same updates arrive where there is no promoted app: in the source repository of an image app, in repositories doorstep does not deploy, and in files of the GitOps repository outside every promoted app, such as tool versions.

doorstep already holds what a merge needs: its GitHub App has *Contents* and *Pull requests* write on the repository, it knows which paths each app covers and which checks are required, and it authenticates and audits callers.

Constraints:

- The merge takes the place of a person's approval, so a wrong merge reaches the cluster. The caller may be wrong, confused or compromised, so nothing it says about the pull request can be trusted.
- Roles are ordered and checked with one comparison ([ADR 0007](0007-authentication-and-roles.md)). A role that can only merge fits nowhere in that order.
- Git's author and committer fields are text that whoever makes the commit chooses. GitHub shows the account that owns the email address, so `commit.author.login` can be forged by anyone who can push.
- The repository may have no branch protection, so anyone with write access can push to a bot's branch.
- GitHub is eventually consistent and cuts off long lists.

## Decision

### 1. One endpoint, off unless configured

`POST /api/v1/repos/{owner}/{repo}/pulls/{number}/merge` squash-merges one pull request at exactly the head commit the caller names, if the base branch is at exactly the commit the caller names. It exists only when `delegated_merge` is configured, with at least one approver and one author. The request carries the head commit, the commit of the base branch it was reviewed against, a reason, the approver's policy version and a link to its evidence, all required, and whether the change is a migration.

### 2. An allowlist of tokens that can do nothing else

`delegated_merge.approvers` names API tokens. A caller must be on the list and its token must have exactly the role `viewer`; a listed token with a higher role is refused. A `viewer` can read and change nothing, so an approver can merge what passes the checks and cannot deploy, roll back, cancel, block, freeze or report a gate. No role implies approval: an admin who is not on the list is refused.

Revoking the token takes effect at once on every replica: each request looks the token up in Postgres, and it is looked up again immediately before the merge. A revoked name cannot be used again. Removing the approver from the configuration takes effect when doorstep restarts.

### 3. doorstep verifies the pull request itself

doorstep refuses unless all of these hold, read from GitHub during the request:

- The pull request is open, not a draft, from a branch of the same repository, and merges into the `source.branch` of a promoted app or the `branch` of a listed repository (decision 8).
- Its head is the approved commit.
- The base branch is at the commit the approver reviewed against. What a merge does depends on both: an old version pinned elsewhere, or a line next to the changed one, can have arrived on the base branch since the review. Otherwise the answer is `base_moved`, and the approver has to look again. The base also moves when this very pull request is merged, so doorstep reads the pull request once more before it says so, and answers `503` if it cannot tell.
- Its author is in `delegated_merge.authors`, or in the `authors` a listed repository has instead, by numeric account ID.
- Every commit on it, and every push to its branch, is the author's (decision 4).
- Every file it changes is under the `promote.paths` of a promoted app or the `paths` of a listed repository, and matches no never-merge path. Both names of a renamed file count. The never-merge paths are the built-in `.github/**` and `**/*[Dd]oorstep*/**`, which cover a configuration of doorstep kept under a path that names it, plus `never_merge_paths`. The global `default_never_merge_paths` lifts the built-in ones for files of promoted apps, and an entry's own setting lifts them for that entry's paths.
- The same holds for what the merge would change on the base branch, read from the test merge GitHub prepares. Git follows renames when it merges, so a change to a file that the base branch has since moved lands at the new path.
- Every app and listed repository it changes names required checks, and all of them are green on the approved commit. An empty list, which elsewhere means every check, is refused because a commit nothing has tested yet would satisfy it.
- With the migration flag, every app it changes reads the `Doorstep-Migration` trailer ([ADR 0015](0015-migration-aware-releases.md)), so the flag is never silently ignored. For a listed repository that means the image apps deployed from its branch, and where no app deploys anything the pull request changes, the flag is a refusal. The flag is on when the approver asks for it or when the pull request's title, description or any of its commits carries the trailer. The approver can raise it and never lower it.

Incomplete data is a refusal. GitHub lists at most 300 files in a comparison, so 300 or more are refused, as are more than 100 commits and an empty list. Data GitHub has not computed yet, such as a file count that still belongs to an earlier base, or cannot return, answers `503` and the caller tries again.

### 4. What proves who made the change

| GitHub data | Trusted | Why |
| --- | --- | --- |
| Pull request author (`user.id`) | yes | the account GitHub authenticated when the pull request was opened |
| Actor of each branch update, from the repository activity API | yes | the account GitHub authenticated for the push; no commit field influences it |
| Verified signature | yes, for the committer | GitHub checked the signature against a key of the committer's account, or against its own key |
| Commit author and committer accounts | only under a verified signature | matched from email addresses that anyone can write |
| Login names | no, except GitHub's own `web-flow` | a login can be renamed and claimed by someone else |

A branch qualifies when the activity API shows an unbroken chain of updates from the approved commit back to the creation of the branch, every one of them a push by the pull request's author. A commit qualifies when its author is the pull request's author, its signature is verified, and its committer is that author or `web-flow`, the account GitHub signs with for commits it makes on an authenticated account's behalf.

Both are needed. A signature alone does not show who assembled the branch: squash-merging another pull request of the same bot into its branch makes a commit that GitHub signs and attributes to the bot, whatever was pushed to that other pull request. A push alone does not show who wrote the commits it carried.

### 5. Between the checks and the merge

- The approved commit is sent with the merge request, and GitHub refuses the merge if the head is another commit by then.
- Comparisons, commits and checks are read by commit ID. The last step before the merge, after the audit row is written and the token is looked up again, reads the base branch and the pull request once more, both at the same time, and any difference is a refusal.
- GitHub's merge API cannot pin the base branch or its commit, so a change between that last read and the merge cannot be prevented. It is detected afterwards: doorstep reads the pull request and the merge commit back, and reports success only when the branch that received the commit is the one it checked and the merge commit's parent is the commit the approver named.

Two things can happen in that moment:

- **The base branch moves.** The change lands on a newer commit of the same branch, together with content the approver did not see. doorstep answers `merged_onto_moved_base`, never success, and writes a `merge.result` row with that outcome and both commits. This holds for every merge doorstep made, also when another request than the one being answered made it: the trailers show that. There is nothing to undo at once, because the queue and gates still decide whether it deploys. The approver is told and has to involve a person, so there is no notification, except when the result is only found in the background: then nobody was told, and `merge.misplaced` goes out with both commits, unless the merge was made for a later request that named the new commit. GitHub's rule that branches must be up to date before merging closes this window where it is available, at least one status check is required there, and the App cannot bypass it. A merge queue does not, because it merges onto whatever is newest.
- **The pull request is retargeted.** The change lands on another branch. When that is an app's `deploy/<app>`, Argo CD runs it without the queue, gates or freezes, together with whatever else the pull request's branch holds that the deploy branch does not, which can include merges still waiting to be promoted. doorstep answers `merged_into_wrong_base`, never success, writes a `merge.result` row with that outcome and the branch, logs an error and sends the `merge.misplaced` notification, once per merge commit. The `Doorstep-Approved-Base` and `Doorstep-Approved-Base-Commit` trailers name the branch and the commit that were checked, so a repeated request gets the same code. Anyone who may merge can write that trailer, so it only decides what the caller is told: an alert needs an accepted request in the audit log.

A merge whose result is not established, because GitHub cannot be read back or doorstep stops in between, is settled without the caller. The accepted `merge.request` row is the record of it: every minute doorstep looks for accepted requests older than three minutes without a final `merge.result`, reads the pull request and the merge commit, records the result and alerts if the branch is wrong. This works across restarts and replicas. A merge that still cannot be verified after 15 minutes raises one `merge.misplaced` alert that says so, and doorstep keeps trying for seven days.

doorstep does not undo a misplaced merge, because it cannot know what else has used that branch since. An operator has to: on `deploy/<app>`, request a deploy of the commit that should run, which builds on top of the misplaced commit, or revert the commit on the branch; on any other branch, revert it. The change is still missing from the source branch, so it needs a new pull request. Whoever retargeted the pull request had write access and is named in its timeline.

Retargeting needs write access to the repository. Without branch protection that person could write to `deploy/<app>` directly. Where rules protect those branches and the App may bypass them, the race gives them something they could not do alone: a change of a listed author, already checked and approved, on a protected branch. An install that relies on such rules leaves the App off the bypass list of every branch it does not need to write.

### 6. The record

doorstep writes the whole squash message. The subject names the apps, or the listed repository, and the pull request's number, such as `Update ntfy (#42)`, and the body is trailers: `Doorstep-Approved-By`, `Doorstep-Approved-Head`, `Doorstep-Approved-Base`, `Doorstep-Approved-Base-Commit`, `Doorstep-Approval-Reason`, `Doorstep-Approval-Policy`, `Doorstep-Approval-Evidence` and, when asked for, `Doorstep-Migration: true`. The pull request's title and description are left out, because anyone who can edit them could write trailers, skip CI on the source branch or close issues. The approver's values are refused rather than cleaned when they are not one line of printable text, contain square brackets, which every directive that skips CI needs, or name an issue together with a word GitHub reads as closing it.

Every authenticated request writes a `merge.request` audit row with its outcome, refusals and unreadable requests included. The row for an accepted request is written before the merge, and without it nothing is merged; a `merge.result` row follows with what happened. Once a merge was attempted, a failing audit log no longer changes the answer, so the caller always learns that something was merged. Alerts are recorded as `merge.alert`, which is what keeps them from repeating. The reason, policy version and evidence are the approver's claims and are recorded as such.

### 7. A repeated request succeeds

A pull request already merged into the source branch at the approved commit is a success, whoever merged it, and the answer says so, which commit it was merged onto, and whether the merge commit carries the migration trailer. If doorstep merged it onto another commit than the one the request names, the answer is `merged_onto_moved_base` again; a request that names the commit it was merged onto succeeds, because then that is what was reviewed. Somebody else's merge onto another commit is their decision and not a refusal. When someone else merges while a request is being handled, the trailers on the merge commit show that it was not doorstep, and the audit log records `already_merged` instead of crediting the approver. When GitHub's answer to the merge is lost, doorstep reads the pull request until it knows; if it still does not, or cannot read which branch received the merge, it answers `503` and the same request can be sent again. GitHub refuses a merge with the same status for lasting reasons and for passing ones, such as a base branch that has just moved, and documents no way to tell them apart. Only messages known to be lasting are answered with `merge_rejected`; everything else is `503`, and a repeated request goes through every check again. A missing *Workflows* permission and a GitHub App that is not installed on the repository are lasting too, and have codes of their own, because an operator can change them.

### 8. Repositories and paths without a promoted app

`delegated_merge.repositories` lists them, each entry with a repository, a branch, the paths that may be merged and the checks that must be green. Nothing is allowed by default: paths and checks are required. Every check above applies unchanged.

- A pull request can change files of promoted apps and of entries together. Each file needs at least one that covers it, and the rules of all that cover it apply: checks, authors and protected paths add up.
- `default_never_merge_paths: false` on an entry lifts the built-in never-merge paths for that entry's paths only. It is separate from the global setting, so neither changes the other by accident. Explicit `never_merge_paths`, global and the entry's own, are never lifted.
- An entry cannot name a branch doorstep writes itself, such as `deploy/<app>`, because a merge there would skip the queue and gates. For the same reason an entry never covers the file doorstep writes an image app's pin to.
- An entry can name notification targets for `merge.misplaced`, since a repository without an app has none.
- GitHub refuses a merge that writes a workflow file by an App without *Workflows*. doorstep's App does not need that permission otherwise. If an operator grants it, only the token for merging such a change asks for it.

## Options considered

### Who may approve

#### An allowlist of tokens with the role `viewer` (chosen)

Pros:

- Grants one action and nothing else, checked in one place.
- Follows the `reporters` allowlist of external gates ([ADR 0014](0014-external-gates-and-commit-status-mirror.md)).
- Needs no change to roles, tokens or the database, and revocation works as for any token.

Cons:

- Authorisation for this endpoint lives in the configuration, apart from the roles.
- Removing an approver from the configuration needs a restart, so the immediate way is to revoke its token.
- An approver can read everything a `viewer` can.

#### A new role between `viewer` and `deployer`

Pros:

- One authorisation concept, shown wherever roles are.

Cons:

- Ordered roles would give the power to merge to every `deployer` and `admin`, and everything below the new role to the approver, including gate reports.
- A database constraint, the configuration and the documentation of every role would change for one caller.

#### Scopes on tokens

Pros:

- Precise, and would serve other narrow callers.

Cons:

- A second authorisation model, with a column, CLI flags and an answer for sessions, which [ADR 0014](0014-external-gates-and-commit-status-mirror.md) already weighed and rejected.

### Where an approver may merge besides promoted apps

#### Listed repositories with their own paths and checks (chosen)

Pros:

- One endpoint, one approver and one set of checks for every kind of repository.
- Each repository opens only the files named for it, and lifting the built-in protection is visible in the configuration.

Cons:

- Every repository needs an entry and an installation of the GitHub App, whose write permissions then reach it.
- Paths and checks of an image app's repository are written down apart from the app.

#### A flag on each app

Pros:

- Settings sit next to the app they concern, and its checks are reused.

Cons:

- Does not cover repositories doorstep does not deploy, or GitOps files that belong to no app.

#### Only promoted apps

Pros:

- Everything an approver merges passes a queue and gates.

Cons:

- Most dependency updates outside the GitOps repository still wait for a person, or need a second merging service with credentials of its own.

### The text of the squash commit

#### Written by doorstep, without the pull request's title (chosen)

Pros:

- Nothing an author writes reaches the commit, so there is nothing to filter.

Cons:

- `git log` names the app and the pull request, not the version it moves to. doorstep's own pages still show the pull request's title.

#### The pull request's title, filtered

Pros:

- The history reads as it does for merges by a person.

Cons:

- Filters for directives and keywords miss spellings GitHub accepts, such as nested brackets, repeated spaces and zero-width characters.

### A merge that could not be read back

#### Settled in the background from the audit log (chosen)

Pros:

- Covers a lost answer, an unreadable GitHub and a crash alike, without the caller.
- The audit row written before the merge already holds what is needed, so there is no new table.
- Most short outages end in a recorded result and no alert.

Cons:

- A misplaced merge is reported up to a few minutes late in this case.
- One more periodic query, and several replicas can record the same result twice. The alert is still sent once.

#### An alert at once that the merge is not verified

Pros:

- Less code.

Cons:

- Silent after a crash between the merge and the alert, and when the notification is lost.
- Every short GitHub outage asks a person to check a merge that is nearly always right.

### What happens when the base branch has moved

#### The approver names the commit it reviewed against (chosen)

Pros:

- Nothing unreviewed is merged, apart from the moment described in decision 5.
- The approver decides what it has to repeat. One that only searches the repository again needs no new review.

Cons:

- Every merge into the branch puts all other approvals out of date. On a busy branch an approver has to ask again often.

#### Merge onto whatever is there

Pros:

- No approval is ever out of date.

Cons:

- The approver cannot know what it approved: a merge is the pull request's change on top of a base it never saw.

#### doorstep writes the merge commit itself

It would create the commit on top of the named one through the Git Data API and move the branch only forward, which GitHub refuses if the branch has moved.

Pros:

- Pins the base commit and the branch, with no moment left.

Cons:

- GitHub does not show the pull request as merged, so its history, the links from commits to pull requests and the bot's own bookkeeping break.
- doorstep would write to the source branch directly, past the rules GitHub applies to merging pull requests.

### Who performs the merge

#### doorstep, after its own checks (chosen)

Pros:

- The approver holds no GitHub credential, so a compromised approver can at most merge changes by a listed author, to promoted paths, that passed their checks.
- doorstep already has the permissions, the path rules and the required checks.

Cons:

- doorstep's write access is now used for other authors' changes, so a defect in these checks merges unapproved code.
- doorstep repeats, in code, what branch protection would enforce where it is available.

#### The approver, with its own GitHub credential

Pros:

- No change to doorstep.

Cons:

- GitHub cannot limit a credential to merging: *Contents* write can push anything to any branch.
- On a plan without branch protection nothing checks paths, authors or required checks.

#### GitHub auto-merge

Pros:

- GitHub enforces the rules, with no code here.

Cons:

- Not available for private repositories on a free plan, which is the case this serves.
- Required checks and reviews cannot express promoted paths, and the reviewer needs an account with write access.

### How authorship is established

#### Push history and verified signatures (chosen)

Pros:

- Rests only on accounts GitHub authenticated and signatures it checked.
- Needs no permission beyond *Contents* read.

Cons:

- Authors that push unsigned commits cannot be used. A bot running as a GitHub App gets signed commits when it commits through GitHub's API.
- A pull request that anyone else pushed to stays refused until its branch is created again, even when the author overwrote that push.
- GitHub does not document how long it keeps repository activity. A branch whose creation is no longer listed, or with more than 100 updates, is refused.

#### Commit author accounts alone

Pros:

- One field, already in the responses doorstep reads.

Cons:

- Anyone who can push can write the bot's email address into a commit.

#### Verified signatures alone

Pros:

- Independent of push history and its retention.

Cons:

- A commit GitHub signs for a squash merge names the author of the merged pull request, not whoever pushed its content.

### Which files the merge changes

#### The pull request's comparison and GitHub's test merge, by commit ID (chosen)

Pros:

- The result cannot change while it is being read, and it covers where renames on the base branch put a change.
- The 300-file limit is known, and reaching it is a refusal.

Cons:

- The test merge is computed in the background, so the first request after a push can get `503`.
- A pull request with 300 or more files cannot be merged this way.

#### The pull request's paginated file list

Pros:

- Lists up to 3000 files.

Cons:

- It describes whatever the head is at the time of each page, so a push between pages mixes two versions.
- It does not show what the merge does to a base branch that has moved on.

#### Requiring the branch to be up to date with the base

Pros:

- The merged tree is exactly the tree that was tested.

Cons:

- Every merge puts every other open pull request out of date, so each needs a rebase, new checks and a new approval in turn.

The allowlist, doorstep as the merging party and the combined proof of authorship were chosen because each removes a credential or a claim that would otherwise have to be trusted. The price is more checks in doorstep and some refusals that a person has to resolve by merging.

## Consequences

- Routine updates of promoted apps and listed repositories can be approved without a person and without giving the reviewer access to GitHub. Every other change still needs a person's merge.
- A merge is no longer always a person's decision. `git log` shows which merges were delegated, to whom, why and under which policy.
- An approver that is wrong can merge a bad version from a listed author. The queue, gates, freezes and rollback apply to it as to any merge, but only where doorstep deploys the change. A merge of files no app covers takes effect however that repository works, which in a GitOps repository can be at once.
- An entry that lifts the built-in never-merge paths can let an approver merge doorstep's own configuration, or workflows that read the repository's secrets. That is the operator's decision for each entry.
- The accounts in `authors` become as powerful as the approver allows: whoever controls one of them can propose a change that passes every check here. A shared account that any workflow can use, such as `github-actions[bot]`, proves nothing about who made a change and does not belong on the list.
- A check passes by name, as everywhere in doorstep. Anyone with write access to the repository can post a commit status with the name of a required check. Without branch protection they could also merge by themselves. Where the source branch is protected and the App may bypass that protection, a person with write access but no right to merge can have doorstep's merge carry a change whose checks they reported themselves, provided a listed author made it and the approver accepts it. Leaving the App off the bypass list keeps GitHub's own rules in force for these merges, as `merge_rejected`.
- Never-merge paths cover doorstep's configuration only where its path names doorstep. An install that keeps it elsewhere lists that path.
- A misplaced merge needs a person at once. Without a notification target that receives `merge.misplaced` it is only logged and audited, which doorstep warns about when it starts.
- Requests that are refused also write audit rows, which are kept forever, so any token with the role `viewer` can add to the audit log.
- The merge at GitHub and its audit rows cannot share a transaction. A crash between them leaves an accepted `merge.request` without a `merge.result` until doorstep runs again and settles it.
- Notifications are best effort ([ADR 0006](0006-notifications-are-best-effort.md)), so one can be lost although its `merge.alert` row exists. The audit log and the error log still have the misplaced merge.
