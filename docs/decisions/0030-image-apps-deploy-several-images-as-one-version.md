# 0030: Image apps deploy several images as one version

- Status: Accepted
- Date: 2026-12-28

## Context

An image app has one `image`: one repository, one pin and one digest that is its version ([ADR 0001](0001-go-and-core-design.md)). An application repository often builds more than one image from a commit, such as an API and a web frontend, and runs them together. The images are only tested together, the API image may carry database migrations the frontend depends on, and both are pinned in one kustomization. With one image per app they need two apps, which queue, gate, fail and roll back on their own, so a failed gate can leave the new API with the old frontend.

Constraints:

- An app with one image must behave, store and read exactly as before, with the same configuration file.
- The previous release must keep running on the migrated database, and existing deployments must stay readable ([ADR 0023](0023-one-release-schema-compatibility.md)).
- A pin is one commit or one pull request that doorstep can check in full before merging it ([ADR 0005](0005-pin-commits-and-trailers.md)). Argo CD must never see half a version.
- Blocks, rollback targets, `same_version`, the check after the after gates and the queue compare versions in SQL and in Go, everywhere as one digest.
- A commit that changes only the frontend should not restart the API. CI stamps the commit into every image, so digests always differ and cannot show that nothing changed ([ADR 0024](0024-skip-commits-that-change-nothing-deployable.md)).

## Decision

### Configuration

An image app lists either one `image` with its `pin`, or 2 to 10 `images`, never both. An entry has a `repository`, a `pin` (`kustomize` or `yaml`, as for one image, under the app's `gitops.path`), a `resolve_timeout` and optional `paths`. The keys and their meaning are those of `promote.images`, so there is one way to describe an image. Images are tagged with the full commit SHA, all of them for every commit.

All pins of an app are in one file: the kustomization of `gitops.path`, or one YAML file. Configuration that names two files is refused.

### The set is the version

A deployment of such an app holds a set of images, each with its repository, digest, the commit whose tag it was resolved from and the digest it replaced. The version is the *digest of the set*: a SHA-256 over the sorted `repository@digest` references, written `sha256:<hex>`. It is a digest in form only; no registry holds it.

Everything that compares versions uses that digest unchanged: blocks, rollback targets, `same_version`, `already deployed`, diagnoses, history filters, the CLI, the API and the UI. The state machine, the queue and the block rules have no case for several images. A rollback returns to a set, so it restores every image, and it blocks the set it replaced together with its commit. The images of the replaced set are not blocked one by one, since it is not known which one failed and the target may share some of them.

A block may also name one image's digest. It then refuses every set that contains it, for deploys and as a rollback target.

### Storage

`deployments` gains two nullable columns: `images`, the set as JSON, and `images_digest`. `image_digest` stays null for a set. A release that does not know the columns therefore sees such a deployment as one without a digest, which it refuses to pin and to roll back to, instead of pinning a digest no registry holds.

A rollback goes only to a deployment with the same repositories as the app has configured. A deployment from before the app had several images, or with another list of them, does not say what every image should be, so it is neither offered nor accepted.

### Resolve all, then write once

`resolving` resolves every image before anything is written. While a tag is missing the deployment waits, each image up to its own `resolve_timeout`; when one runs out, the deployment fails and nothing is pinned. The pin then sets every digest, and the source ref with `gitops.pin_source_ref`, in one edit of the one file: one commit, or one pull request that brings exactly that file. The after-gates check reads all pins again and fails the deployment when any of them, or the source ref, was changed by someone else.

The commit names the application commit in its subject and carries one `Doorstep-Image: <repository>@<digest>` trailer per image and a `Doorstep-Previous-Image` for what it replaced, with `Doorstep-Digest` and `Doorstep-Previous-Digest` holding the digests of the sets, so a `Doorstep-Block` in git can be matched to the pin it refers to.

### An image nothing changed for is left alone

With `paths`, an image keeps its running digest when nothing it is built from changed. Every one of these must hold, otherwise the image of the commit being deployed is used:

- The digest pinned now is the one the newest succeeded deployment recorded for that repository. After a failed or cancelled deployment, or a hand edit, what is pinned is not known to work and the image is replaced.
- Every path exists and is identical, by git object, in the commit that image was built from and in the commit being deployed. The commit the image was built from is stored with it and travels with it when it is kept and when it is rolled back to, so commits that were skipped, failed or rolled back in between need no special case.
- Neither the deployment nor any deploy since the commit the image was built from is flagged as a migration ([ADR 0015](0015-migration-aware-releases.md)), including one that was rolled back, so the image that carries a migration always ships with it, whether or not `paths` name the migration files.
- The running digest is not blocked, and the tag it was resolved from still has it in the registry.
- The commit differs from the one the image was built from. Deploying the same commit again resolves its tags again, which picks up an image that was built again.

`source.ignore_paths` does not apply to `paths`: it decides whether a commit deploys at all, and a changed file under `paths` may be in the image. Files shared by several images are listed in each of them.

### Staging

A staging file has no `image` for such an app and lists all of them under `images`, as it does for a promoted app with `promote.images` ([ADR 0027](0027-ephemeral-staging-before-the-prod-pin.md)). An image that is left alone is listed too, so staging runs the set production will run. A template written for `image` cannot render such a file, and one file it cannot render stops every Application of its ApplicationSet, so these apps default to a staging branch of their own, `doorstep-staging-images`.

## Options considered

### The version: a digest of the set (chosen), the first image's digest, the commit, or a list compared everywhere

The digest of the set makes one comparable value of the version, so every comparison, unique index and trailer that takes a digest keeps working. Its cost is a digest that looks like an image digest and is not one; the API, CLI and UI show the images beside it. The first image's digest is the same for two versions that differ in the second image, which breaks targets, blocks and `same_version`. The commit is not a version, because the same commit resolves differently when an image is kept. Comparing lists would touch every query and the block table.

### Storage: columns on `deployments` (chosen) or a table `deployment_images`

A set is written and read as a whole with its deployment, like the files of a block. A table makes per-image queries natural, but adds a join or a second query to each of the many places that read deployments, for a filter that JSON containment answers. Storing the set's digest in `image_digest` would save a column, but an earlier release would accept such a row as a rollback target and pin a digest that does not exist.

### One digest per app plus extra pins that follow it

Keeps `image` as the version and lets doorstep write further pins for the same commit. Smallest in configuration, but the extra images have no digest in the history, a rollback has to resolve their tags again and may find them gone or moved, and blocks and checks do not see them.

### Several apps deployed in lockstep

Needs no new kind of deployment, and `promote.after` shows how one app can wait for another. But two apps write two commits, so Argo CD can sync one without the other, a failure of the second has to roll back an app that already succeeded, and every freeze, block and rollback has to be repeated or coupled across apps.

### Turning the app into a promoted app

A promoted app pins several images in one promotion commit ([ADR 0025](0025-promoted-apps-deploy-through-forward-only-branches.md)), but it deploys content of the GitOps repository and resolves images that repository builds. An application repository's commits are not promotion candidates. The configuration keys, the staging file's list and the reading of git trees are shared; the version of a promoted app, its deploy branch and its content blocks are not.

### Pins in several files

Would need the Git Data API for the pin commit, whose compare-and-set is on the branch head, so every unrelated commit on a busy GitOps branch conflicts ([ADR 0005](0005-pin-commits-and-trailers.md)), and a pull request check over several files. One file covers a kustomization and a values file.

### What to compare an image with: the commit it was built from (chosen) or the last deployment's commit

Comparing with the last deployment is a shorter range, but needs a rule for each way that deployment can have ended, and relies on every earlier decision to keep the image having been right. Comparing git objects rather than a list of changed files has no limit on the number of files and gives an answer for diverged and backward deploys.

### Blocking each image of a replaced set

Would stop a later set that still holds one of them, but a rollback cannot tell which image failed, and an image both sets share would be blocked while it runs.

## Consequences

- Images of one commit reach the cluster, are gated and are rolled back together, in one GitOps commit.
- An app cannot be rolled back past the point where its list of images changed; deploying an earlier commit does that instead.
- `paths` that miss a file an image is built from leave a stale image running. Leaving `paths` out always takes the new image.
- A frontend-only deploy keeps the API's digest, and Argo CD changes nothing about it. The first deploy after a failure, and every release flagged as a migration, replaces all images.
- A consumer of the API or webhooks that reads `digest` as an image digest is wrong for such an app; `images` has the real ones.
- Going back to a release that does not know `apps[].images` needs the app taken out of the configuration, or given back one `image`, first: unknown keys stop a start. The app's unfinished deployments must be finished or cancelled before that, because one that has not resolved its images yet names only the first, and the earlier release would deploy that one alone. Deployments that recorded a set are refused as pins and rollback targets there, and say so.
