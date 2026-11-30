# Development

[CONTRIBUTING.md](../CONTRIBUTING.md) is the short entry point; this is the detail.

## Toolchain

Tools (Go, golangci-lint, just, actionlint, git-cliff, kustomize, kubeconform) are pinned in `mise.toml` and checksum-locked in `mise.lock`; CI uses the same files.

```sh
mise trust ./mise.toml
mise install
```

`GOTOOLCHAIN=local` stops `go` from downloading another toolchain. Run commands in the mise environment (an activated shell or `mise exec -- <cmd>`).

## Tasks

`just` with no arguments lists the recipes.

| Recipe | What it does |
| --- | --- |
| `just check` | `fmt-check`, `vet`, `lint`, `lint-actions`, `tidy-check`, `test`: what CI runs. Run it before pushing |
| `just fmt` / `just fmt-check` | format with gofumpt and goimports / show differences |
| `just vet` | `go vet ./...` |
| `just lint` | `golangci-lint run` |
| `just tidy-check` | fail if `go.mod`/`go.sum` are not tidy |
| `just test [args]` | `go test -race -shuffle=on -count=1 [args] ./...` |
| `just build` | static binary at `bin/doorstep`; `DOORSTEP_VERSION` stamps a version |
| `just image` | container image `doorstep:<version>` (override with `DOORSTEP_IMAGE`); needs a container engine |
| `just vuln` | `govulncheck`; needs network, not in `check` |
| `just deadcode` | reports code only tests call; must print nothing; needs network, not in `check` |
| `just lint-actions` | `actionlint` over `.github/workflows` |
| `just lint-manifests` | `kustomize build` of the base and examples, checked with `kubeconform -strict`; needs network, not in `check` (CI runs it separately) |
| `just changelog [args]` | `git-cliff`; `--unreleased` previews the next notes |
| `just run [args]` | `go run ./cmd/doorstep serve [args]` |
| `just clean` | remove `bin/` and `coverage.out` |

`just deadcode` allows two test seams, `metrics.Metrics.Gatherer` and `store.WithoutSessionLock`; remove anything else it reports.

Two hermetic tests guard non-Go files, both part of `just test`:

- `deploy/kustomize/manifests_test.go`: env vars are known settings, ports match defaults, security context, RBAC, rolling update and digest pinning are not weakened, every `config.yaml` validates. Renaming a setting or changing a default fails it until the manifests follow.
- `docs/docs_test.go`: relative links and anchors resolve, the README links every document, the decision index matches each record's status, and `docs/configuration.md` covers every `DOORSTEP_*` variable, config key and flag in `internal/config` and `internal/cli`.

## Integration tests

Postgres tests read `DOORSTEP_TEST_DATABASE_URL` and skip when it is unset. `DOORSTEP_TEST_REQUIRE_DATABASE=true` makes them fail instead; CI sets it. Locally:

```sh
container=$(docker run -d --rm -e POSTGRES_PASSWORD=doorstep -p 127.0.0.1:0:5432 postgres:18-alpine)
port=$(docker port "$container" 5432 | cut -d: -f2)
export DOORSTEP_TEST_DATABASE_URL="postgres://postgres:doorstep@127.0.0.1:$port/postgres?sslmode=disable"
export DOORSTEP_TEST_REQUIRE_DATABASE=true
just test
docker stop "$container"
```

`internal/store/storetest` gives each test its own schema (`t_<random hex>`, dropped afterwards, no `CREATEDB` needed), so tests run in parallel on one database:

- `storetest.Open(t)`: a migrated `*store.Store`.
- `storetest.DatabaseURL(t)`: a URL whose `search_path` is a fresh empty schema, for tests that open the store or run commands.
- `storetest.Pool(t, url)`: a raw `pgxpool.Pool` for SQL from other packages.

`TestEmbeddedMigrationsFollowCompatibilityPolicy` needs no database: it rejects destructive statements outside `NNNNN_contract_*.sql` migrations and checks the compatibility floor ([database.md](database.md#compatibility-across-one-release)).

To run the binary against the same container:

```sh
export DOORSTEP_DATABASE_URL="$DOORSTEP_TEST_DATABASE_URL"
bin/doorstep migrate status
bin/doorstep serve
```

## Signing in locally

A loopback public URL may use `http` (cookies then drop the `__Host-` prefix and `Secure`):

```sh
export DOORSTEP_PUBLIC_URL=http://localhost:8080
bin/doorstep serve --config dev.yaml
```

Give `dev.yaml` an `auth` section pointing at a local issuer (Dex, Keycloak, Authentik) or a GitHub OAuth App with callback `http://localhost:8080/auth/callback`, and `default_role: admin` ([authentication.md](authentication.md)). For API access without a provider: `bin/doorstep token create --name dev --role admin`, sent as `Authorization: Bearer <token>`.

## Argo CD locally

doorstep uses only the kubeconfig you name, never `$KUBECONFIG` or `~/.kube/config`:

```sh
kind export kubeconfig --name homelab --kubeconfig /tmp/kind-homelab.yaml
bin/doorstep argocd status blog --config dev.yaml --kubeconfig /tmp/kind-homelab.yaml --kube-context kind-homelab
```

`DOORSTEP_KUBECONFIG` and `DOORSTEP_KUBE_CONTEXT` (or the `kubernetes` config section) do the same. For exec credential plugins (EKS, GKE, AKS), use `kubectl proxy` and a kubeconfig pointing at `http://127.0.0.1:8001` ([argocd.md](argocd.md#with-a-kubeconfig)).

## Test fakes

Tests never touch real GitHub, registries, clusters or identity providers:

| Fake | Package | Provides |
| --- | --- | --- |
| GitHub | `internal/github/githubtest` | App JWT checks, installation lookup and token minting, extra handlers via `Handle` |
| Registry | `internal/registry/registrytest` | plain-HTTP OCI registry; `Push(name, tag)` returns the digest |
| Argo CD | `internal/argocd/argocdtest` | Application `get`/`watch`, status injection, `Kubeconfig(t)` |
| OIDC | `internal/auth` tests | fake issuer on `httptest`, plus a fake GitHub |

## The engine end to end

`internal/cli/engine_integration_test.go` runs the real `serve` against a test database and all the fakes (`newEngineFixture`); a webhook push runs through every state to `succeeded`. Serve tests that configure apps must use the fixture, because `serve` refuses apps without GitHub and Kubernetes.

`TestMVPDeploysAMergedPullRequestAndRollsBack` (`internal/cli/mvp_acceptance_test.go`) is the MVP acceptance test ([ADR 0021](decisions/0021-mvp-acceptance-evidence.md)): webhook intake, lineage via the API, Slack messages, `doorstep rollback` and `doorstep blocks`. Run it with `go test -race -count=1 -run TestMVP ./internal/cli/`. The same flow on real systems is [mvp-walkthrough.md](mvp-walkthrough.md).

`TestEngineHandsOverMidSyncToANewReplica` and `TestEngineResumesAfterALostLease` simulate a rolling update of doorstep ([self-hosting.md](self-hosting.md#what-happens-during-a-self-deploy)): a second replica finishes a `syncing` deployment with one pin commit and each notification sent once. The lost-lease test takes about 20 seconds.

## Continuous integration

`.github/workflows/ci.yml` runs on pull requests, pushes to `main`, and weekly (Monday 06:23 UTC, `govulncheck` only). Jobs:

- `check`: `just check` and `just build`, with a digest-pinned `postgres:18-alpine` service and both test variables set.
- `lint-manifests`: `just lint-manifests`.
- `govulncheck`: `just vuln`.
- `migration-trailer` (pull requests): fails if `internal/store/migrations` changes and no commit message has a `Doorstep-Migration: true` line ([database.md](database.md#compatibility-across-one-release)).
- `image`: builds a `linux/amd64` image and checks that `doorstep version` reports version, commit and commit time, then builds `linux/amd64` and `linux/arm64`. On pushes to `main` it pushes that build as `ghcr.io/sharpintelligence/doorstep:<commit SHA>`, which the self-hosted install deploys ([self-hosting.md](self-hosting.md)).

Actions are pinned by commit SHA, the default token is read-only, and superseded pull request runs are cancelled. Dependabot proposes weekly grouped updates. Releases: [releasing.md](releasing.md).

## Container image

The `Dockerfile` cross-compiles a static binary into distroless `static` nonroot; both base images are digest-pinned. The builder's Go version must match `mise.toml` (`GOTOOLCHAIN=local` fails otherwise). `.dockerignore` is an allowlist (`go.mod`, `go.sum`, `cmd`, `internal`).

## Conventions

- No code comments or doc comments; directives such as `//go:embed` are fine.
- Standard library `testing` only, table-driven with `t.Run` and `t.Parallel`; `httptest` for HTTP.
- No package-level mutable state, no `init()`, no global logger; inject dependencies.
- `log/slog`; depguard rejects `io/ioutil`, `github.com/pkg/errors`, testify, logrus, zap and zerolog.
- Package layout and dependency rules: [architecture.md](architecture.md).
