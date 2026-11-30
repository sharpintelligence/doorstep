# Releasing

Pushing a version tag runs `.github/workflows/release.yml`. A release names a version for other installs; the project's own install deploys every merge into `main` instead ([self-hosting.md](self-hosting.md), [ADR 0022](decisions/0022-self-hosting-follows-main.md)).

## Cutting a release

1. Pick a commit on `main` with green CI that the self-hosted install deployed successfully ([Dogfooding](#dogfooding)).
2. Preview notes: `just changelog --unreleased`.
3. Tag and push:

   ```sh
   git tag -s vX.Y.Z
   git push origin vX.Y.Z
   ```

Tags with a hyphen (`v0.2.0-rc.1`) become prereleases. Never re-use or move a tag. Signing is a convention; the enforced control is the `v*` tag ruleset ([One-time setup](#one-time-setup)).

Tags never change the compatibility floor; contract migrations set it when they merge ([database.md](database.md#compatibility-across-one-release)).

> The first release containing migration `00012_schema_compatibility.sql` cannot be reverted to the binary before it, which refuses the migrated schema. Say so in its notes and tell self-hosted installs to take a database backup first ([self-hosting.md](self-hosting.md#safeguards)).

## Dogfooding

Before tagging a commit, confirm its self-deployment reached `succeeded`, soak included, in the web UI or via `GET /api/v1/apps/doorstep/deployments`. The release rebuilds the commit and pushes it only as `:vX.Y.Z`; it never touches the `:<commit SHA>` image.

## What the workflow does

Jobs run in sequence with least-privilege tokens, so the GitHub Release appears only after the image is signed and attested.

| Job | Permissions | Work |
| --- | --- | --- |
| `build` | `contents: read`, `packages: write` | rejects tags not matching `^v[0-9]+\.[0-9]+\.[0-9]+(-[0-9A-Za-z.-]+)?$` or not on `origin/main`; builds `linux/amd64` and `linux/arm64`; pushes to GHCR |
| `sbom` | `packages: read` | SPDX SBOM per platform with syft |
| `attest` | `packages: write`, `id-token: write`, `attestations: write` | provenance for the index and each platform, SBOM attestations, cosign signatures |
| `release` | `contents: write` | git-cliff notes plus digest and verification commands; `gh release create` |

The build job cannot mint OIDC tokens, the signing job runs no build, and the tag reaches shell steps only through `env`. Tests are not re-run: CI already ran on the protected `main` commit.

## Image tags

- Releases: `ghcr.io/sharpintelligence/doorstep:vX.Y.Z`, signed and attested.
- CI: `ghcr.io/sharpintelligence/doorstep:<40-character commit SHA>` for every commit on `main`, unsigned, used by the self-hosted install.

No tag ever moves, and there is no `latest` or floating tag. Release notes give the index `@sha256:` digest. To resolve a tag:

```sh
crane digest ghcr.io/sharpintelligence/doorstep:v0.1.0
docker buildx imagetools inspect ghcr.io/sharpintelligence/doorstep:v0.1.0
```

Images carry the standard `org.opencontainers.image.*` labels; `doorstep version` reports the version, commit and commit time.

## What is attested

- SLSA build provenance (`actions/attest-build-provenance`) for the index and each platform manifest.
- An SPDX JSON SBOM per platform manifest (syft, `actions/attest-sbom`).
- A keyless cosign signature on the index and, recursively, each platform manifest.

Attestations live in the GitHub attestation store and in the registry as referrers. Buildx's built-in provenance and SBOM are off, so the index holds exactly two platform manifests.

## Verifying an image

Signature:

```sh
cosign verify ghcr.io/sharpintelligence/doorstep@sha256:<digest> \
  --certificate-identity-regexp '^https://github.com/sharpintelligence/doorstep/\.github/workflows/release\.yml@refs/tags/v' \
  --certificate-oidc-issuer https://token.actions.githubusercontent.com
```

Provenance:

```sh
gh attestation verify oci://ghcr.io/sharpintelligence/doorstep@sha256:<digest> \
  --repo sharpintelligence/doorstep \
  --signer-workflow sharpintelligence/doorstep/.github/workflows/release.yml
```

SBOM, against a platform manifest digest (find it with `docker buildx imagetools inspect`):

```sh
gh attestation verify oci://ghcr.io/sharpintelligence/doorstep@sha256:<platform-digest> \
  --repo sharpintelligence/doorstep \
  --signer-workflow sharpintelligence/doorstep/.github/workflows/release.yml \
  --predicate-type https://spdx.dev/Document/v2.3
```

## After a release

Update the digest in `deploy/kustomize/examples/homelab/kustomization.yaml`. The base keeps its placeholder ([install.md](install.md#pinning-the-image)).

## One-time setup

- Make the GHCR package public after the first release (new packages start private).
- Add a ruleset restricting creation, update and deletion of `v*` tags to maintainers.
- Protect `main` (pull requests only, no force pushes or deletions): merging deploys the project's own install.

## Changelog

Notes come from `git-cliff` with `cliff.toml`; there is no `CHANGELOG.md`. History is squash-merged pull request titles, not conventional commits: the config strips bead IDs, links pull requests, groups Dependabot `Bump` commits under Dependencies and lists the rest under Changes. Final releases use `--ignore-tags '-'`, so notes span from the previous final release; preview with `just changelog --latest --ignore-tags '-'`.

## Why these tools

- git-cliff: one static binary, read-only, previewable locally, pinned in `mise.toml`. release-please needs conventional commits; goreleaser would duplicate the `Dockerfile` and `justfile`.
- GitHub attestations: keyless, Sigstore-backed, checked by `gh attestation verify`.
- Cross-compilation instead of QEMU: the binary is pure Go and the final stage has no `RUN`.
- cosign and syft versions are pinned in the workflow.
- `release.yml` runs only on tags; `just lint-actions` and CI's `image` job exercise its syntax and the image build on every pull request.
