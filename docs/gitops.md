# GitOps pins

doorstep deploys an image by writing its digest into the GitOps repository Argo CD syncs from. It never clones: it reads and writes one file through the GitHub Contents API as the GitHub App, so commits are attributed to and signed by the App. App settings are in [configuration.md](configuration.md#pin-strategies); the reasoning is in [ADR 0005](decisions/0005-pin-commits-and-trailers.md).

## What gets edited

doorstep changes one value in one file. Comments, blank lines, key order, indentation, quoting and CRLF line endings are kept byte for byte; the YAML is never re-serialised. After editing, doorstep re-parses the file and checks that only the pin changed.

### `kustomize` strategy

doorstep reads `kustomization.yaml`, `kustomization.yml` or `Kustomization` (first found) in `gitops.path`, finds the one `images` entry whose `name` is `pin.kustomize.image`, and sets its `digest`, inserting the line below `name` if missing:

```diff
 images:
   - name: ghcr.io/example-user/blog   # the blog
-    digest: sha256:1111111111111111111111111111111111111111111111111111111111111111
+    digest: sha256:2222222222222222222222222222222222222222222222222222222222222222
```

- The entry must already exist. doorstep does not add one, because kustomize silently ignores a misnamed entry.
- `newName` and `newTag` are left alone. With both a tag and a digest, the digest decides what is pulled, so a leftover `newTag` is harmless.
- Other entries, including ones other apps pin, are fine.

### `yaml` strategy

doorstep reads `pin.yaml.file` in `gitops.path` and follows `pin.yaml.path`: a segment is a key on a mapping, or a numeric index on a sequence. The value must already exist and be a string; a placeholder `""` is fine.

Helm values with `format: digest` and `path: image.digest`:

```diff
 image:
   repository: ghcr.io/example-user/blog
-  digest: ""  # set by doorstep
+  digest: "sha256:2222222222222222222222222222222222222222222222222222222222222222"  # set by doorstep
```

A manifest with `format: reference` and `path: spec.template.spec.containers.0.image`:

```diff
-          image: ghcr.io/example-user/blog:1.0
+          image: ghcr.io/example-user/blog@sha256:2222222222222222222222222222222222222222222222222222222222222222
```

Multi-document files work if exactly one document has a value at the path.

### What cannot be edited

doorstep refuses rather than guesses (`ErrUnsupportedYAML`, file untouched):

- block scalars (`|`, `>`) or values spanning several lines;
- anchors, explicit tags, aliases on the path, or a merge key (`<<`) in the holding mapping;
- null values (`digest:`, `~`, `null`) or non-strings; use `""` as a placeholder;
- a flow-mapping `images` entry (`{name: ..., newTag: ...}`) without a `digest` key yet;
- invalid YAML.

Only regular files up to 1 MiB are read.

## Commit messages

```text
deploy(blog): pin ghcr.io/example-user/blog@sha256:222222222222

Deploy ghcr.io/example-user/blog@sha256:2222...2222 to blog, built from example-user/blog@0123456789abcdef0123456789abcdef01234567.

Doorstep-App: blog
Doorstep-Deployment: 42
Doorstep-Kind: deploy
Doorstep-App-Commit: example-user/blog@0123456789abcdef0123456789abcdef01234567
Doorstep-Image: ghcr.io/example-user/blog
Doorstep-Digest: sha256:2222222222222222222222222222222222222222222222222222222222222222
Doorstep-Previous-Digest: sha256:1111111111111111111111111111111111111111111111111111111111111111
```

A rollback uses `rollback(<app>)` in the subject. Trailers, in order:

| Trailer | When | Value |
| --- | --- | --- |
| `Doorstep-App` | always | app name |
| `Doorstep-Deployment` | always | deployment id |
| `Doorstep-Kind` | always | `deploy` or `rollback` |
| `Doorstep-App-Commit` | always | `owner/repo@<sha>` the image was built from |
| `Doorstep-Image` | always | image repository |
| `Doorstep-Digest` | always | digest now pinned |
| `Doorstep-Previous-Digest` | the file held a digest | digest replaced |
| `Doorstep-Rollback-Of` | rollbacks | deployment being reverted |
| `Doorstep-Block` | pending blocks, one per digest | digest that must not deploy again until unblocked |
| `Doorstep-Unblock` | pending unblocks, one per digest | digest whose block is cleared |
| `Doorstep-URL` | `server.public_url` set | link to the deployment |

Blocks are recorded in Postgres first and ride on the app's next pin commit; no commit is written just for a trailer ([rollback.md](rollback.md#blocks-in-git), [ADR 0009](decisions/0009-blocks-in-postgres-mirrored-to-git.md)).

The trailers are a durable contract: previous digests and blocks can be recovered from git history if the database is lost. Values with control characters are rejected, so trailers cannot be forged.

## Deploy modes

### `commit`

doorstep pushes one commit to `gitops.branch`, as a compare-and-set on the file's blob. Only a concurrent change to the same file conflicts; doorstep then re-reads and retries up to 5 times (backoff from 200 ms, capped at 10 s), so apps sharing a kustomization can deploy at once. Persistent conflicts fail with `ErrConflict`.

Branch protection or a ruleset refusal fails at once with `ErrBranchProtected`. On a protected branch, put the App on the bypass list or use `pull_request` mode.

### `pull_request`

1. doorstep commits the edit to `doorstep/<app>-<deployment id>`, created from `gitops.branch` (or reset to it if left over without an open pull request).
2. It opens a pull request against `gitops.branch`, or adopts the one it opened before.
3. It polls every 10 s and **squash-merges** it itself. There is no human step: merging the app change was the approval ([ADR 0001](decisions/0001-go-and-core-design.md)). Required status checks on the GitOps repository are honoured, because GitHub refuses the merge until they pass.
4. If the branch is behind and the base requires up-to-date branches, doorstep updates it. If it conflicts with the base, doorstep closes it and starts again from the current base, at most three times.
5. After the merge it deletes the branch. The squash commit is what Argo CD syncs.

If the pull request is not merged within 30 minutes the step returns `ErrMergeTimeout` and leaves it open; the engine keeps retrying until the deployment has been pinning for 45 minutes, then fails it and closes the pull request, so a failed deployment's pull request is never left to be merged later.

- Closing the pull request by hand fails the deployment (`ErrPullRequestClosed`).
- If someone else merges it, doorstep accepts it only if `gitops.branch` then holds exactly the desired value; otherwise `ErrPinOverwritten`.
- doorstep only merges what it wrote: the branch must be in the GitOps repository itself, change only the pin file, and match doorstep's edit of the current base byte for byte; the merge is pinned to the checked commit. A fork or extra files fails with `ErrPullRequestTampered` and the pull request is left open for a person. If only the pin file differs, doorstep rewrites its edit before merging.
- doorstep recognises pull requests it closed itself by a fixed sentence in the description. Anyone who can edit descriptions can add it, which makes doorstep start over rather than stop. That is deliberate: people with write access to the GitOps repository can already change what Argo CD deploys.

#### Repository settings

- Enable **Allow squash merging**.
- Required status checks work: doorstep waits for them.
- Required reviews cannot be satisfied by doorstep. Put the App on the bypass list, or pull requests stall until the timeout. The checks above make the self-merge safe.
- *Automatically delete head branches* is fine.

## Restarts

Every step is find-or-create with no extra state. If `gitops.branch` already holds the desired value, nothing is written, and doorstep reports, from the last 20 commits touching the file:

- the commit whose trailers name this app, digest and deployment; else
- the newest commit naming this app and digest; else
- no commit. doorstep never reports another app's commit.

So a crash after a commit or merge never produces a second commit.

A pin that landed and was later replaced is never written back: `Pin` fails with `ErrPinOverwritten`. The one exception is a rollback confirming its pin before it succeeds ([rollback.md](rollback.md#the-late-pin-race)), which writes the rollback's digest again: a new commit, or a new pull request from the same branch.

## Troubleshooting

| Error | Meaning | What to do |
| --- | --- | --- |
| `ErrPinNotFound` | no kustomization or YAML file, no `images` entry named `pin.kustomize.image`, or nothing at `pin.yaml.path` | add the entry or a placeholder, or fix the configuration |
| `ErrAmbiguousPin` | duplicate entries or keys, or the path in several documents | remove the duplicate |
| `ErrUnsupportedYAML` | see [What cannot be edited](#what-cannot-be-edited) | rewrite the value as a single-line string |
| `ErrConflict` | the file kept changing, or the pull request kept conflicting | retry later; look for something rewriting the file in a loop |
| `ErrBranchProtected` | protection or a ruleset refused the direct commit | add the App to the bypass list, or use `pull_request` mode |
| `ErrPinOverwritten` | this pin landed but the branch now holds another value | nothing to repair; deploy again if this digest should be live |
| `github.ErrRefNotFound` | `gitops.branch` missing, or the App cannot see the repository | fix `gitops.branch` or the installation's repository selection |
| `ErrPullRequestClosed` | someone closed doorstep's pull request | queue the deployment again if it should ship |
| `ErrPullRequestTampered` | the pull request is from a fork or changes other files | inspect and close it |
| `ErrMergeTimeout` | not mergeable in 30 minutes; retried until 45 minutes of pinning | check required checks and reviews on the GitOps repository |
| `github.ErrFileTooLarge`, `github.ErrNotAFile` | over 1 MiB, or a directory, symlink or submodule | pin a smaller regular file |
| `403 Resource not accessible by integration` | the App lacks *Contents* or *Pull requests* write, or the repository is not selected | see [github-app.md](github-app.md#permissions) |
