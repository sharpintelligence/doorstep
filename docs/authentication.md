# Authentication and roles

Two kinds of callers authenticate on the public listener:

- **People** sign in through one identity provider, a generic OpenID Connect issuer (Authentik, Authelia, Keycloak, Dex, Pocket ID, ...) or GitHub, and get a server-side session cookie.
- **Programs** (CI jobs, scripts, the CLI's API commands) send `Authorization: Bearer dsp_...`.

Both resolve to a role ([ADR 0007](decisions/0007-authentication-and-roles.md)). There is no switch that disables authentication.

## Roles

Each role may do everything the rows above it may, plus:

| Role | May |
| --- | --- |
| `viewer` | read the UI and API: queue, locks, history, gate results, audit log |
| `reporter` | post [`external` gate](gates.md#external) results; for CI jobs, which then cannot roll back, freeze or cancel |
| `deployer` | request deploys and rollbacks, create and clear blocks, cancel deployments, take and release freeze locks |
| `admin` | administer API tokens in the web UI |

> **A `reporter` token is not scoped to an app.** By default it can post results for every `external` gate of every app, so a leaked CI token of one repository could pass another app's production gates. List allowed actors in each external gate's `reporters` ([configuration.md](configuration.md#gates)), give each CI job its own token, and set `--expires-in`.

Roles govern operating doorstep, not what ships. A merge to the deployed branch is the approval ([ADR 0001](decisions/0001-go-and-core-design.md)): webhook-triggered deploys need no role, and no role can deploy an unmerged commit.

Any deployer may clear any block, including one a rollback or an admin created; that is how a fixed version returns to automatic deploys, and the audit row records who did it.

## API tokens

Tokens are managed with the CLI, which talks to the database directly: whoever holds the database URL already controls doorstep, so there is no bootstrap password. It works through `kubectl exec`.

```sh
doorstep token create --name ci-blog --role deployer --expires-in 720h
doorstep token list
doorstep token revoke ci-blog
kubectl exec deploy/doorstep -- doorstep token revoke ci-blog --actor alice
```

- `create` prints the token once on stdout (details on stderr), so `TOKEN=$(doorstep token create ...)` captures just the token. It cannot be shown again.
- `--name` (required) is unique forever, even after revocation: lowercase letters, digits, `.`, `_`, `-`, starting with a letter or digit, at most 63 characters.
- `--role` (required): `viewer`, `reporter`, `deployer` or `admin`.
- `--expires-in`: a Go duration; `0` (default) never expires.
- `list` shows role, creation, expiry, last use (updated at most once a minute) and state (`active`, `expired`, `revoked`).
- `revoke` takes effect on the next request.

The commands take the same database flags and environment variables as [`doorstep migrate`](configuration.md#doorstep-migrate), but do not migrate: they fail with `database schema is not up to date; run doorstep migrate first` when behind. `create` and `revoke` write audit rows. In a container the OS user (such as `nonroot`) says nothing about who acted, so pass `--actor NAME` or `DOORSTEP_ACTOR=NAME` (the flag wins); the actor becomes `cli:NAME`, else `cli:<OS user>`.

A token is `dsp_` plus 43 base64url characters (32 random bytes); the prefix lets secret scanners spot leaks. Only its SHA-256 hash is stored.

## Sign-in

Sign-in needs:

1. `server.public_url` (`--public-url`, `DOORSTEP_PUBLIC_URL`), such as `https://deploy.example.com`: `https`, or `http` only for `localhost`, `127.0.0.1` or `::1`; no path. Register `<public_url>/auth/callback` as the redirect URI.
2. Exactly one of `auth.oidc` or `auth.github`.
3. Role mapping in `auth.roles`, and optionally `auth.default_role`.

Without a provider the `/auth/*` routes are not mounted and only API tokens work. Keys: [configuration.md](configuration.md#auth); `doorstep config validate` checks them.

### OpenID Connect

```yaml
server:
  public_url: https://deploy.example.com
auth:
  oidc:
    issuer_url: https://auth.example.com/application/o/doorstep/
    client_id: doorstep
    client_secret_file: /etc/doorstep/secrets/oidc-client-secret
  roles:
    admin:
      groups: [homelab-admins]
    deployer:
      groups: [developers]
      users: [alice@example.com]
```

Register doorstep as a confidential client with the authorization code flow. doorstep always uses PKCE (S256), `state` and `nonce`.

- Scopes default to `openid profile email groups`; set `auth.oidc.scopes` if the provider names its groups scope differently.
- Groups come from the `groups` claim (`auth.oidc.groups_claim`), a list or a single string. The actor ID is `oidc:<sub>`; `preferred_username` (`auth.oidc.username_claim`) is only a display label.
- Claims come from the verified ID token, plus missing ones from UserInfo (after checking `sub`), so providers that return groups only from UserInfo, like Authelia, work.
- An unreachable issuer only stops sign-in: `serve` logs `identity provider unreachable` and starts anyway; failures are remembered for 5 s so sign-ins fail fast.
- Signing out ends the doorstep session, not the provider's.

Provider notes:

- **Authentik**: OAuth2/OpenID provider (confidential) and an application. Issuer `https://<host>/application/o/<slug>/`. It has no `groups` scope (groups come with `profile`), so set `scopes: [openid, profile, email]`.
- **Authelia**: client with `token_endpoint_auth_method: client_secret_basic` (or `_post`), `require_pkce: true`, `pkce_challenge_method: S256`, scopes `openid profile email groups`. Issuer is Authelia's root URL.
- **Keycloak**: confidential client with standard flow. Add a *Group Membership* mapper with claim name `groups` and *Full group path* off (or match full paths like `/admins`). Issuer `https://<host>/realms/<realm>`.
- **Dex** and **Pocket ID** work with the defaults.

### GitHub

```yaml
server:
  public_url: https://deploy.example.com
auth:
  github:
    client_id: Ov23liExample
    client_secret_env: DOORSTEP_GITHUB_CLIENT_SECRET
  roles:
    admin:
      users: ["id:583231"]
    deployer:
      groups: [example-org/platform]
    viewer:
      groups: [example-org]
```

The client is either:

- **An OAuth App** with callback `https://deploy.example.com/auth/callback`. doorstep requests `read:org`, which sees private org and team memberships. Simplest when rules use teams.
- **doorstep's GitHub App** ([github-app.md](github-app.md)): add the callback URL and a client secret. The user token sees only what the App's permissions and installations allow: org rules need the App installed on the org, team rules also need *Members: read*. If granting that to the deploying App is not acceptable, use an OAuth App.

The user's token is used once during sign-in (`GET /user`, and only if rules need them, org memberships and teams, up to 10 pages of 100), then discarded. For GitHub Enterprise Server (`https://<host>/api/v3`) the OAuth endpoints are `https://<host>/login/oauth/authorize` and `.../access_token`.

GitHub users are matched by numeric ID, never login, because logins can be renamed and re-registered. `users` entries are `id:<ID>`; `doorstep config validate` rejects logins. Find an ID with `gh api users/<login> --jq .id`. The actor ID is `github:<id>`.

### Role mapping

`auth.roles` maps each role to `groups` and `users`. doorstep checks `admin`, `deployer`, `reporter`, `viewer` in that order and grants the first match. With no match it grants `auth.default_role`; if that is empty (default), sign-in is refused with `403`.

| Provider | `groups` match | `users` match |
| --- | --- | --- |
| `oidc` | groups claim values, case-sensitive | `sub` exactly, or `email` case-insensitively when `email_verified` |
| `github` | `org` or `org/team-slug`, case-insensitive | `id:<numeric user ID>` |

The role is fixed at sign-in. Changes to groups or `auth.roles` apply at the next sign-in, so `auth.session_ttl` bounds how long a removed user keeps access; [revoke sessions](#ending-sessions) to cut it now.

## Sessions and cookies

- A session row stores the SHA-256 hash of a random 32-byte token, the identity and the role; the cookie holds the token. Sessions live in Postgres, so any replica serves any request.
- Sessions last `auth.session_ttl` (default `12h`, `5m` to `720h`) from sign-in, with no extension or refresh. No provider tokens are stored.
- `POST /auth/logout` deletes the session. Expired sessions are cleaned up as new sign-ins start.
- At most 10,000 sign-ins may be in progress; beyond that `GET /auth/login` answers `503` with `Retry-After`.
- With an `https` public URL the cookies are `__Host-doorstep-session` and `__Host-doorstep-login`: `Secure`, `HttpOnly`, `SameSite=Lax` (needed for the provider's redirect back), `Path=/`. With loopback `http` they drop the `__Host-` prefix and `Secure`.

### Ending sessions

```sh
doorstep session list
doorstep session revoke --user alice
doorstep session revoke --user github:583231
doorstep session revoke --all
```

- `revoke --user` matches username (case-insensitive), subject or actor ID (`provider:subject`); prefer the actor ID. `--all` signs everyone out.
- Revocation applies on the next request. The user can sign in again with whatever role the current configuration grants; to keep them out, also remove them from `auth.roles` or their groups.
- Each `revoke` writes a `session.revoke` audit row, even when nothing matched. The commands take the same database and `--actor` flags as `doorstep token`.

### The sign-in flow

1. `GET /auth/login?return_to=/path` stores the state hash, nonce, PKCE verifier and return path for 10 minutes, sets a short-lived login cookie and redirects to the provider.
2. `GET /auth/callback?code=...&state=...` checks the state against the cookie, consumes it (single use), exchanges the code, verifies the identity, maps the role, creates the session, writes an `auth.login` audit row and redirects back.

`return_to` must be a path on doorstep (one leading `/`, no scheme, host, backslash or control characters); anything else becomes `/`. Callback errors show a generic message and log the cause.

## CSRF protection

Session-authenticated requests with an unsafe method must pass both:

1. Go's `http.CrossOriginProtection` (Fetch Metadata and `Origin`), trusting the public URL's origin.
2. A per-session CSRF token in the `X-CSRF-Token` header or `csrf_token` form field, derived from the session token with HMAC-SHA256.

Failures get `403 {"error":"forbidden"}`, or for browser form posts an HTML `403` saying nothing changed and to reload (usually a tab older than the latest sign-in). Forms are read with a 1 MiB limit. Bearer-token requests are exempt, since browsers never attach one.

## Request handling

Every route on the public listener goes through the authentication middleware except `/healthz`, `/readyz`, `/metrics` (when on the main listener) and the signature-verified GitHub webhook.

1. A bearer token is checked first. An invalid, expired or revoked token is `401` at once, with no fallback to the cookie.
2. Otherwise a valid session cookie authenticates, subject to CSRF. An unknown or expired cookie is cleared.
3. Otherwise the request is anonymous. API routes answer `401` with `WWW-Authenticate: Bearer realm="doorstep"`; UI pages redirect to sign-in.

Too low a role is `403`. Response bodies never say why authentication failed. Failures are logged at `warn` without token material.

Actors are recorded as strings such as `user:oidc:3f2a...`, `user:github:583231`, `token:ci-blog`, `cli:alice` or `system`.

## Audit log

`audit_log` records who asked doorstep to do something; `deployment_events` records what happened to a deployment. Each row has the time, actor (kind, ID, name), role, action, app and environment, deployment ID and a JSON detail. Rows are written in the same transaction as the action.

| Action | Written by |
| --- | --- |
| `auth.login`, `auth.logout` | sign-in and sign-out |
| `token.create`, `token.revoke` | `doorstep token` and the Tokens page (`origin.via: ui`) |
| `session.revoke` | `doorstep session revoke` |
| `deploy.request`, `deploy.cancel` | [manual deploys and cancellation](api.md#manual-deploys-and-cancellation) (API, UI, CLI); details `{commit, urgent, created, reason, migration}` and `{from_state, reason, pin_commit_sha}` |
| `rollback.request` | [rollback requests](rollback.md) |
| `block.create`, `block.clear` | adding a new block, clearing one |
| `gate.report` | [external gate reports](api.md#external-gate-results) that change the stored report; details `{gate, phase, status, message, url}` |
| `lock.acquire`, `lock.release` | taking and releasing freezes (API, UI, CLI); details `{scope, reason, expires_at}` and `{scope, owner, reason, locked_at}`. Expiry and reminders are only in `lock_events` ([locks.md](locks.md#notifications-and-audit)) |

The table is append-only: a trigger rejects `UPDATE`, `DELETE` and `TRUNCATE`, and there are no foreign keys, so rows outlive apps and deployments. Denied requests are not logged, so anonymous traffic cannot grow it. There is no retention; rows are kept forever.

View it on the UI's Audit page, or query it:

```sql
SELECT occurred_at, actor_kind || ':' || actor_id AS actor, actor_role, action, app, environment, deployment_id, detail
FROM audit_log
ORDER BY id DESC
LIMIT 50;
```

Contributors: a new endpoint must wrap its route in `RequireRole` (or `RequireRoleOrLogin` for UI pages) and record its audit row with `RecordAudit` in the same transaction as the action ([architecture.md](architecture.md#dependency-rules)).
