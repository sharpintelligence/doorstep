# One GitHub App for several accounts

[Installing](install.md#2-github-app) creates one GitHub App. doorstep looks up the installation of each repository it touches (`GET /repos/{owner}/{repo}/installation`) and mints a token for it, so a single App serves repositories in any number of accounts and organizations. This page covers what that exposes when the App is shared across accounts.

## Sharing one App

An App created with **Only on this account** can be installed only there. To install it on another account or organization, change **Advanced → Make public** on the App, then have that account install it and select the repositories to deploy. Keep the GitOps repository in the installation you own; other accounts install the App only on their app repositories.

A repository with no installation, or with a suspended one, fails its GitHub calls and the error names the repository.

## Permissions are the same everywhere

GitHub applies one permission set to every installation of an App. doorstep needs **Contents: Read and write** only on the GitOps repository, to write pins, but another account that installs a public App grants Contents write on whatever repositories it selects. doorstep requests every installation token with the App's full permission set and does not narrow it per repository, so whoever holds the private key has Contents write on every repository the App is installed on.

doorstep does not support a second, read-only App for app repositories. It would need an App chosen per repository in the configuration, a second key and webhook secret, and a second set of installation caches. That is a lot of machinery for a boundary that a few practices cover:

- Install the App on other accounts with **Only select repositories**, never **All repositories**.
- doorstep writes file contents only in the GitOps repository, under `gitops.path` (and to `deploy/<app>` branches for [promoted apps](promoted-apps.md)). In an app repository it reads commits and posts commit statuses and deployments, which need their own permissions, not Contents write. The extra Contents write on an app repository is a risk from a compromised key, not something doorstep uses.
- Treat the private key like a credential for every installed repository: store it as a Secret, rotate it ([install.md](install.md#rotating-secrets)), and let other accounts see in their **Settings → GitHub Apps** what the App can do before they install it.
- On a free plan, branch protection and rulesets are not available for private repositories, so nothing but `gitops.path` stops a pin write from touching other files in the GitOps repository. For a hard boundary, give doorstep-managed pins their own GitOps repository, or use a ruleset that restricts the App to that path.

## What a public App shows

A public App has a page at `https://github.com/apps/<slug>`, visible to anyone, that includes its **Homepage URL** and description. Its sign-in flow, when the App is also used for [sign-in](install.md#sign-in-and-tokens), redirects the browser to the **Callback URL**.

- **Homepage URL:** set it to the project URL, `https://github.com/sharpintelligence/doorstep`, rather than your doorstep host. It is only a link on the App page.
- **Callback URL:** this must be `<server.public_url>/auth/callback`, so it reveals the hostname people sign in at to the people who sign in and, in the App's settings, to its owners. If that hostname resolves only inside your network, the name reveals nothing reachable from outside, but anyone who sees it can still learn that the name exists, and DNS wildcards and certificate transparency logs can expose it anyway. If that matters, do not use the App for sign-in: use an OAuth App or your OIDC provider, which are private to your account, and leave the callback URL empty on the App.
- **Webhook URL:** GitHub shows it only to the App's owners, but the webhook must still be reachable from GitHub. Leave the webhook inactive when it is not, and the poller finds new commits instead.

## Who can install a public App

Anyone can install a public App on their own repositories, and GitHub then sends that installation's events to your webhook URL, signed with your webhook secret. doorstep acts only on repositories named in `config.yaml`:

- **Pushes and check events** are matched against the configured apps by repository and branch. An event for any other repository matches no app, so doorstep tracks nothing, makes no GitHub API call for it, and answers `200`.
- **Installation lookups and tokens** happen only for a configured app's repositories (and the GitOps repository), never for a repository that merely appears in an event.
- **Installation events** only evict doorstep's cached installation and tokens.
- **Sign-in** is separate: being able to sign in through a public App grants no role. Roles come from `auth` in `config.yaml`, matched by numeric user ID.

A stranger who installs the App therefore only adds webhook traffic (a push delivery is recorded by its ID, then nothing more happens) and cannot deploy or read anything through doorstep. To stop even that traffic, suspend or delete the unwanted installation from the App's **Advanced** settings, or make the App private again once no other account needs it.
