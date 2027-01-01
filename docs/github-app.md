# One GitHub App for several accounts

[Installing](install.md#2-github-app) creates one GitHub App. doorstep looks up the installation of each repository it touches (`GET /repos/{owner}/{repo}/installation`) and mints a token for it, so a single App serves repositories in any number of accounts and organizations. This page covers what that exposes when the App is shared across accounts.

## Sharing one App

An App created with **Only on this account** can be installed only there. To install it on another account or organization, change **Advanced → Make public** on the App, then have that account install it and select the repositories to deploy. Keep the GitOps repository in the installation you own; other accounts install the App only on their app repositories.

A repository with no installation, or with a suspended one, fails its GitHub calls and the error names the repository.

## Permissions are the same everywhere

GitHub applies one permission set to every installation of an App. doorstep needs **Contents: Read and write** only on the GitOps repository, to write pins, but another account that installs a public App grants Contents write on whatever repositories it selects, so whoever holds the private key has Contents write on every repository the App is installed on.

doorstep's own tokens carry less. Each installation token it mints is narrowed to the one repository the call targets and to the permissions that kind of call needs:

| Calls | Repository | Permissions |
| --- | --- | --- |
| Read branches, commits, comparisons, check runs, commit statuses and pull requests: CI results, change detection, migration labels, ancestry checks | each app repository and the GitOps repository | Checks, Contents, Pull requests, Commit statuses: read |
| Post commit statuses: gate statuses and `doorstep/<app>/blocked` | the commit's repository | Commit statuses: write |
| Create GitHub deployments and their statuses | the deployed commit's repository | Deployments: write |
| Write pins, pin pull requests, staging overlays and `deploy/<app>` branches, and read what they build on | the GitOps repository, and a [promoted app](promoted-apps.md)'s repository | Contents: write, Pull requests: write |
| [Merge for an approver](promoted-apps.md#merge-through-an-approver), only when `delegated_merge` is configured; its checks, including who pushed the branch, use the read token above | a promoted app's repository, and the repositories in `delegated_merge.repositories` | Contents: write, Pull requests: write; also Workflows: write for a change to [workflow files](#workflow-files), if granted |

Merging for an approver needs no permission beyond these, except for workflow files. Every token also carries Metadata: read, which every App has. Contents write goes only into tokens for the GitOps repository and for promoted apps' repositories, which hold their `deploy/<app>` branches, and into the token that merges for an approver in a listed repository; tokens for any other app repository are read-only apart from commit statuses and deployments.

doorstep never requests more than the installation grants, as the installation lookup reports it. A permission the installation lacks, for example a new one its owner has not accepted yet, is left out of the token, and the calls that need it fail as they would have with the full set. If GitHub refuses to narrow a token to the repository by name, doorstep logs `github refused a token for one repository` as a warning and mints the token for all of the installation's repositories instead, still with only that call's permissions. That token can reach the installation's other repositories. If GitHub refuses that too, doorstep drops its cached installation and looks it up again on the next call.

### Workflow files

GitHub refuses a merge that writes a file under `.github/workflows` by an App without the **Workflows** permission. doorstep does not need that permission for anything else, and [install.md](install.md#2-github-app) leaves it out. Without it, an approver's merge of such a change is answered with `workflows_not_permitted`, and a person has to merge the pull request.

To let an approver merge workflow updates, for example of pinned actions, do all of this:

1. In `delegated_merge.repositories`, list `.github/workflows/**` under the entry's `paths` and set its `default_never_merge_paths: false`.
2. Give the App **Workflows: Read and write** and accept the change on each installation. doorstep asks for it only in the token that merges such a change.

Whoever can change a workflow can usually read the repository's Actions secrets, and the permission applies to every repository the App is installed on.

doorstep does not support a second, read-only App for app repositories. It would need an App chosen per repository in the configuration, a second key and webhook secret, and a second set of installation caches. That is a lot of machinery for a boundary that narrowed tokens and a few practices cover:

- Ask other accounts to install the App with **Only select repositories**, never **All repositories**. The installer chooses, so you cannot enforce it, and the exposure falls on their repositories.
- doorstep writes file contents only in the GitOps repository, under `gitops.path` (and to `deploy/<app>` branches for [promoted apps](promoted-apps.md)), and with `delegated_merge` it also merges other authors' pull requests into a promoted app's `source.branch` and the repositories you list there. The Contents write the App holds on an app repository is a risk from a compromised private key, not from a leaked doorstep token.
- Treat the private key like a credential for every installed repository: store it as a Secret, rotate it ([install.md](install.md#rotating-secrets)), and let other accounts see in their **Settings → GitHub Apps** what the App can do before they install it.
- On a free plan, branch protection and rulesets are not available for private repositories, so nothing but `gitops.path` stops a pin write from touching other files in the GitOps repository. For a hard boundary, give doorstep-managed pins their own GitOps repository, or, where rulesets are available, restrict the paths other than `gitops.path` to everyone except an explicit bypass list that does not include the App.

## What a public App shows

A public App has a page at `https://github.com/apps/<slug>`, visible to anyone, that includes its **Homepage URL** and description. Its sign-in flow, when the App is also used for [sign-in](install.md#sign-in-and-tokens), redirects the browser to the **Callback URL**.

- **Homepage URL:** set it to the project URL, `https://github.com/sharpintelligence/doorstep`, rather than your doorstep host. It is only a link on the App page.
- **Callback URL:** this must be `<server.public_url>/auth/callback`, so it reveals the hostname people sign in at to the people who sign in and, in the App's settings, to its owners. If that hostname resolves only inside your network, the name reveals nothing reachable from outside, but anyone who sees it can still learn that the name exists, and DNS wildcards and certificate transparency logs can expose it anyway. If that matters, do not use the App for sign-in: use an OAuth App or your OIDC provider and leave the callback URL empty on the App. An OAuth App's authorize flow also redirects to its callback for anyone with its client ID, so its hostname is exposed to a similar degree; an OIDC provider keeps the redirect URI in its own configuration.
- **Webhook URL:** GitHub shows it only to the App's owners, but the webhook must still be reachable from GitHub. Leave the webhook inactive when it is not, and the poller finds new commits instead.

## Who can install a public App

Anyone can install a public App on their own repositories, and GitHub then sends that installation's events to your webhook URL, signed with your webhook secret. doorstep acts only on repositories named in `config.yaml`:

- **Pushes** are matched against the configured apps by repository and branch; **check and status events** are looked up among commits doorstep already tracks, by repository and commit. An event for any other repository matches nothing, so doorstep tracks nothing, makes no GitHub API call for it, and answers `200`.
- **Installation lookups and tokens** happen only for a configured app's repositories, the GitOps repository and those in `delegated_merge.repositories`, never for a repository that merely appears in an event.
- **Installation events** only evict doorstep's cached installation and tokens.
- **Sign-in** is separate: being able to sign in through a public App grants no role. Roles come from `auth` in `config.yaml`, matched by numeric user ID.

A stranger who installs the App therefore only adds webhook traffic (a push delivery is recorded by its ID, then nothing more happens) and cannot deploy or read anything through doorstep. To stop even that traffic, ask the installing account to remove its installation, or suspend or delete it from the App's **Advanced** settings; then make the App private again if no other account needs it.
