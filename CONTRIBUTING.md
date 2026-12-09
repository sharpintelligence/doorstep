# Contributing

## Setup

Tools are pinned in `mise.toml`:

```sh
mise trust ./mise.toml && mise install
just            # lists the recipes
just check      # format, vet, lint, actionlint, tidy, tests: what CI runs
```

CI also runs `just lint-manifests`, `just vuln` and an image build. `just deadcode` must print nothing.

## Tests

`just test` runs `go test -race -shuffle=on -count=1 ./...`. Postgres tests read `DOORSTEP_TEST_DATABASE_URL` and skip without it; `DOORSTEP_TEST_REQUIRE_DATABASE=true` makes them fail instead, as in CI:

```sh
container=$(docker run -d --rm -e POSTGRES_PASSWORD=doorstep -p 127.0.0.1:0:5432 postgres:18-alpine -c max_locks_per_transaction=512 -c max_connections=500)
port=$(docker port "$container" 5432 | cut -d: -f2)
export DOORSTEP_TEST_DATABASE_URL="postgres://postgres:doorstep@127.0.0.1:$port/postgres?sslmode=disable"
export DOORSTEP_TEST_REQUIRE_DATABASE=true
just test
docker stop "$container"
```

Each test gets its own schema (`storetest.Open(t)`), so they run in parallel; `max_locks_per_transaction=512` keeps Postgres from failing with `out of shared memory` when many schemas migrate and drop at once. Tests never call real GitHub, registries, clusters or identity providers: use the fakes in `internal/github/githubtest`, `internal/registry/registrytest` and `internal/argocd/argocdtest`; `internal/github/githubtest/apptest` builds a GitHub App client signed in to a `githubtest` server. `internal/cli/engine_integration_test.go` runs the real server end to end against them.

Tests also check non-Go files: `docs/docs_test.go` (links resolve; `docs/configuration.md` lists every setting, flag and environment variable) and `deploy/kustomize/manifests_test.go` (the manifests match the code and stay locked down).

## Conventions

- No code comments; explain in names, commit messages and docs. Directives such as `//go:embed` are fine.
- Standard library `testing`, table-driven, `t.Parallel()`. No testify.
- No package-level mutable state or `init()`; pass dependencies, logger and clock in.
- `log/slog` for logging.
- Docs are for people running doorstep: describe behaviour they rely on, not how the code does it.

## Database migrations

doorstep upgrades itself with a rolling update, so the previous release must keep running on a migrated database.

- Plain SQL in `internal/store/migrations/NNNNN_description.sql`, forward-only. Never edit a merged migration.
- **Expand** in one release: new tables, nullable columns, columns with defaults, new enumeration values (a `text` column with a named `CHECK`, plus the `core` constant).
- **Contract** in a later one, after the expand is deployed: drops, renames, type changes, `NOT NULL`. Put these in `NNNNN_contract_description.sql`, which must raise the floor: `UPDATE schema_compatibility SET min_binary_schema = <newest migration of the release deployed before it>;`. `just check` rejects destructive statements anywhere else.
- Check what the test cannot see: values or JSON shapes old code cannot parse, unique indexes behind `ON CONFLICT`, large backfills that lock tables.
- Name constraints and indexes explicitly, and index every foreign key.
- The self-hosted install flags any release that changes `internal/store/migrations/` (`migrations.paths`), so its backup gate runs and automatic rollback is withheld. A `Doorstep-Migration: true` line in a commit message is an optional extra signal; nothing requires it.

## Decisions

Write an ADR for a decision that is expensive to reverse ([process](docs/decisions/README.md#process)).

## Pull requests

One focused change with an imperative subject; `just check` passes; behaviour changes come with tests and docs. Pull requests are squash merged, and merging to `main` deploys the project's own install. Maintainers track work in [beads](https://github.com/gastownhall/beads) (`bd`); contributors use GitHub Issues and leave `.beads/` alone. In a fresh clone, maintainers run `bd bootstrap` to pull issues from the Dolt remote and `bd hooks install` to add beads' git hooks to the untracked `.git/hooks`.

## Releasing

1. Pick a commit on `main` whose self-deploy succeeded, soak included.
2. Preview notes with `just changelog --unreleased`.
3. `git tag -s vX.Y.Z && git push origin vX.Y.Z`. A hyphen (`v0.2.0-rc.1`) makes a prerelease. Never move a tag.

The release workflow builds `linux/amd64` and `linux/arm64`, pushes `:vX.Y.Z`, attests provenance and an SBOM, signs with cosign and publishes notes from `git-cliff`. Afterwards update the digest in `deploy/kustomize/examples/homelab`.

### Verifying a release image

```sh
cosign verify ghcr.io/sharpintelligence/doorstep@sha256:<digest> \
  --certificate-identity-regexp '^https://github.com/sharpintelligence/doorstep/\.github/workflows/release\.yml@refs/tags/v' \
  --certificate-oidc-issuer https://token.actions.githubusercontent.com
gh attestation verify oci://ghcr.io/sharpintelligence/doorstep@sha256:<digest> \
  --repo sharpintelligence/doorstep \
  --signer-workflow sharpintelligence/doorstep/.github/workflows/release.yml
```

## Vendored htmx

The web UI vendors htmx so it works offline; `internal/web/static/VERSIONS` records its version and checksum, and a test fails if they disagree. To update, take `dist/htmx.min.js` and `LICENSE` from the npm tarball of the new 2.0.x release (check its `integrity`), replace `htmx.min.js` and `htmx.LICENSE`, update `VERSIONS`, read the release notes and run `just check`.

## Security and conduct

Report vulnerabilities privately per [SECURITY.md](SECURITY.md). This project follows the [code of conduct](CODE_OF_CONDUCT.md). Contributions are accepted under Apache-2.0.
