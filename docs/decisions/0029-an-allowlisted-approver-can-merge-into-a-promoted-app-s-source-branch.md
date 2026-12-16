# 0029: An allowlisted approver can merge into a promoted app's source branch

- Status: Proposed
- Date: 2026-12-16

## Context

A merge to a [promoted app](../promoted-apps.md)'s `source.branch` approves the change, and doorstep then decides when it reaches the cluster ([ADR 0001](0001-go-and-core-design.md), [ADR 0025](0025-promoted-apps-deploy-through-forward-only-branches.md)). Most of those merges are dependency updates that a bot proposes, each waiting for a person. An external reviewer can judge many of them, but it has no safe way to merge. GitHub's auto-merge and branch protection are not available for private repositories on a free plan, and a credential with write access to the repository could change anything in it.

doorstep already holds what a merge needs: its GitHub App has *Contents* and *Pull requests* write on the repository, it knows which paths each app covers and which checks are required, and it authenticates and audits callers.

Constraints:

- The merge takes the place of a person's approval, so a wrong merge reaches the cluster. The caller may be wrong, confused or compromised, so nothing it says about the pull request can be trusted.
- Roles are ordered and checked with one comparison ([ADR 0007](0007-authentication-and-roles.md)). A role that can only merge fits nowhere in that order.
- Git's author and committer fields are text that whoever makes the commit chooses. GitHub shows the account that owns the email address, so `commit.author.login` can be forged by anyone who can push.
- The repository may have no branch protection, so anyone with write access can push to a bot's branch.
- GitHub is eventually consistent and cuts off long lists.

## Decision

### 1. One endpoint, off unless configured

`POST /api/v1/repos/{owner}/{repo}/pulls/{number}/merge` squash-merges one pull request at exactly the head commit the caller names. It exists only when `delegated_merge` is configured, with at least one approver and one author. The request carries the head commit, a reason, the approver's policy version and a link to its evidence, all required, and whether the change is a migration.

### 2. An allowlist of tokens that can do nothing else

`delegated_merge.approvers` names API tokens. A caller must be on the list and its token must have exactly the role `viewer`; a listed token with a higher role is refused. A `viewer` can read and change nothing, so an approver can merge what passes the checks and cannot deploy, roll back, cancel, block, freeze or report a gate. No role implies approval: an admin who is not on the list is refused.

Revoking the token takes effect at once on every replica: each request looks the token up in Postgres, and it is looked up again immediately before the merge. A revoked name cannot be used again. Removing the approver from the configuration takes effect when doorstep restarts.

### 3. doorstep verifies the pull request itself

doorstep refuses unless all of these hold, read from GitHub during the request:

- The pull request is open, not a draft, from a branch of the same repository, and merges into the `source.branch` of a promoted app.
- Its head is the approved commit.
- Its author is in `delegated_merge.authors`, by numeric account ID.
- Every commit on it, and every push to its branch, is the author's (decision 4).
- Every file it changes is under the `promote.paths` of a promoted app and matches no never-merge path. Both names of a renamed file count. The never-merge paths are the built-in `.github/**` and `**/*[Dd]oorstep*/**`, which cover a configuration of doorstep kept under a path that names it, plus `never_merge_paths`.
- The same holds for what the merge would change on the base branch, read from the test merge GitHub prepares. Git follows renames when it merges, so a change to a file that the base branch has since moved lands at the new path.
- Every app it changes names `source.required_checks`, and all of them are green on the approved commit. An empty list, which elsewhere means every check, is refused because a commit nothing has tested yet would satisfy it.
- With the migration flag, every app it changes reads the `Doorstep-Migration` trailer ([ADR 0015](0015-migration-aware-releases.md)), so the flag is never silently ignored.

Incomplete data is a refusal. GitHub lists at most 300 files in a comparison, so 300 or more are refused, as are more than 100 commits, an empty list and a file count that differs from the pull request's own. Data GitHub has not computed yet, or cannot return, answers `503` and the caller tries again.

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
- Comparisons, commits and checks are read by commit ID. The base branch and the pull request are read again after all checks, and any difference is a refusal.
- GitHub's merge API cannot pin the base branch. A push to the base, or a change of the pull request's base, in the moment between that last read and the merge is not caught. Both need write access to the repository. The commit that was merged onto is recorded beside the one that was checked, and a difference is logged.

### 6. The record

The squash commit's subject is the pull request's title and number. Its body is written by doorstep alone, as trailers: `Doorstep-Approved-By`, `Doorstep-Approved-Head`, `Doorstep-Approval-Reason`, `Doorstep-Approval-Policy`, `Doorstep-Approval-Evidence` and, when asked for, `Doorstep-Migration: true`. The pull request's description is left out, because its author could write trailers in it. A value that is not one line of printable text is refused rather than cleaned.

Every authenticated request writes a `merge.request` audit row with its outcome, refusals and unreadable requests included. The row for an accepted request is written before the merge, and without it nothing is merged; a `merge.result` row follows with what happened. The reason, policy version and evidence are the approver's claims and are recorded as such.

### 7. A repeated request succeeds

A pull request already merged at the approved commit is a success, whoever merged it, and the answer says so and whether the merge commit carries the migration trailer. When GitHub's answer to the merge is lost, doorstep reads the pull request until it knows; if it still does not, it answers `503` and the same request can be sent again.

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

- Routine updates of promoted apps can be approved without a person and without giving the reviewer access to GitHub. Every other change still needs a person's merge.
- A merge is no longer always a person's decision. `git log` shows which merges were delegated, to whom, why and under which policy.
- An approver that is wrong can merge a bad version from a listed author. The queue, gates, freezes and rollback apply to it as to any merge.
- The accounts in `authors` become as powerful as the approver allows: whoever controls one of them can propose a change that passes every check here. A shared account that any workflow can use, such as `github-actions[bot]`, proves nothing about who made a change and does not belong on the list.
- A check passes by name, as everywhere in doorstep. Anyone with write access to the repository can post a commit status with the name of a required check; they can also merge without doorstep.
- Never-merge paths cover doorstep's configuration only where its path names doorstep. An install that keeps it elsewhere lists that path.
- Requests that are refused also write audit rows, which are kept forever, so any token with the role `viewer` can add to the audit log.
- The merge at GitHub and its audit rows cannot share a transaction. A crash between them leaves an accepted `merge.request` without a `merge.result`, and the trailers on the merge commit show what happened.
