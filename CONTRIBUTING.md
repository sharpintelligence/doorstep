# Contributing

The short version; details are in [docs/development.md](docs/development.md).

## Getting set up

Tools are pinned in `mise.toml` and `mise.lock`:

```sh
mise trust ./mise.toml
mise install
```

Run commands in an activated mise shell or with `mise exec -- <cmd>`.

## The quality gate

```sh
just check
```

Formatting, `go vet`, `golangci-lint`, `actionlint`, the `go mod tidy` check and the tests; CI runs the same. CI also runs `just lint-manifests` (kustomize, kubeconform), `just vuln` (govulncheck) and an image build, which need network access.

## Tests

`just test` runs `go test -race -shuffle=on -count=1 ./...`. Postgres tests read `DOORSTEP_TEST_DATABASE_URL` and skip without it; `DOORSTEP_TEST_REQUIRE_DATABASE=true` makes them fail instead, as in CI. A disposable database:

```sh
container=$(docker run -d --rm -e POSTGRES_PASSWORD=doorstep -p 127.0.0.1:0:5432 postgres:18-alpine)
port=$(docker port "$container" 5432 | cut -d: -f2)
export DOORSTEP_TEST_DATABASE_URL="postgres://postgres:doorstep@127.0.0.1:$port/postgres?sslmode=disable"
export DOORSTEP_TEST_REQUIRE_DATABASE=true
just test
docker stop "$container"
```

## Conventions

- No code or doc comments; name things so the code explains itself. Compiler directives are fine.
- Tests use the standard `testing` package (no testify), are table-driven and call `t.Parallel()`.
- No package-level mutable state or `init()`. Pass dependencies, including logger and clock, through constructors.
- Log with `log/slog`.
- Follow the [dependency rules](docs/architecture.md#dependency-rules).

## Database migrations

doorstep deploys its own upgrades, so the previous release must keep running on a migrated database ([self-hosting](docs/self-hosting.md)). A pull request that adds a file under `internal/store/migrations`:

- Follows expand/contract: add and dual-write in one release; remove only in the next.
- Puts anything that removes or narrows schema in `NNNNN_contract_<description>.sql`, which raises the compatibility floor. `just check` rejects destructive statements elsewhere.
- Passes the [review checklist](docs/database.md#compatibility-across-one-release).
- Has a `Doorstep-Migration: true` line in one of its commits, so the squash-merge message carries it and the self-hosted install flags the release. The `migration-trailer` CI job enforces this; keep the line if you edit the squash message.

## Decisions

Write an ADR for a decision that is expensive to reverse (datastore, trust boundaries, API or configuration shape, security model). See [the process](docs/decisions/README.md#process).

## Documentation

Update docs in the same pull request as the behaviour. Tests check `docs/configuration.md` against the code, every relative link, and the kustomize manifests, so a renamed setting or broken link fails `just check`.

## Issue tracking

Maintainers track work in [beads](https://github.com/gastownhall/beads) (`bd`) under `.beads/`; titles carry the bead ID in parentheses, which the changelog strips. Contributors use GitHub Issues and leave `.beads/` out of pull requests. Agent workflows: [AGENTS.md](AGENTS.md).

## Pull requests

- One focused change, imperative subject line.
- `just check` passes; new behaviour has tests and docs.
- CI passes: check, lint-manifests, govulncheck, image, migration-trailer.
- Justify new dependencies.
- Pull requests are squash merged.

## Security

Do not report vulnerabilities in public issues. Follow [SECURITY.md](SECURITY.md).

## Conduct

This project follows the [code of conduct](CODE_OF_CONDUCT.md).

## License

Apache-2.0; contributions are accepted under the same license.
