# 0007: Authentication and roles

- Status: Accepted
- Date: 2026-12-22

## Context

The HTTP API and web UI request deploys and rollbacks, cancel deployments and freeze targets. These actions need an identity, history must say who did what, and some people should only look. [ADR 0001](0001-go-and-core-design.md) makes the merge the approval, with no role model for what ships; any role model has to fit that.

The audience is homelab operators and small teams. Many run an OpenID Connect provider (Authentik, Authelia, Keycloak, Dex, Pocket ID); all have GitHub, because doorstep needs a GitHub App. doorstep may run several replicas behind one ingress.

## Decision

1. **Roles gate operating doorstep, not what ships.** Ordered roles `viewer < reporter < deployer < admin` (`core.Role`), checked with one comparison (`Role.Allows`). A viewer reads; a reporter may also post external gate reports ([ADR 0014](0014-external-gates-and-commit-status-mirror.md)); a deployer may also request a manual deploy or rollback, cancel a deployment and take or release a freeze; an admin may also administer API tokens. A webhook-triggered deploy of a merged commit needs no role, and no role can make doorstep deploy an unmerged commit or merge one. Merging is open only to the API tokens in `delegated_merge.approvers`, which must have the role `viewer` so that they can do nothing else, and only for pull requests doorstep has verified ([ADR 0029](0029-an-allowlisted-approver-can-merge-into-a-promoted-app-s-source-branch.md)). An approver decides what is merged, not when it deploys.
2. **One sign-in provider per instance**: generic OIDC or GitHub, in the `auth` section, behind one `auth.IdentityProvider`. Configuring both is an error. With neither, only API tokens authenticate. Authentication cannot be turned off.
3. **Deny by default.** Roles are mapped from groups and users in `auth.roles`, highest match wins, and `auth.default_role` is empty unless set, so signing in grants nothing on its own.
4. **API tokens are random, hashed and administered from the CLI.** A token is `dsp_` plus 32 random bytes in base64url; only its SHA-256 is stored. `doorstep token create|list|revoke` uses the database directly, so there is no bootstrap credential. A token can instead be declared in the configuration by its hash alone ([ADR 0030](0030-api-tokens-declared-by-hash-in-the-configuration.md)).
5. **Server-side sessions in Postgres.** The cookie holds a random token; the database holds its hash and an identity snapshot with the role. Sessions have an absolute lifetime (`auth.session_ttl`, default 12 hours) and no refresh. The in-flight sign-in (state, nonce, PKCE verifier, return path) is a single-use database row.
6. **Security attributes derive from one setting.** `server.public_url` must be `https` (or `http` on loopback); it sets the `__Host-` cookie names, the `Secure` flag, the redirect URI and the trusted origin for CSRF.
7. **CSRF is enforced by the authenticator.** Session-authenticated unsafe requests must pass Go's `http.CrossOriginProtection` and present a per-session HMAC token. Bearer-token requests are exempt.
8. **One authentication middleware on the public listener** resolves a `Principal` into the request context; anonymous requests pass through, and handlers opt in with `RequireRole` or `RequireRoleOrLogin`.
9. **An append-only audit log in Postgres.** `audit_log` records actor, role, action, target, deployment and details. Writes go through `(*store.Store).RecordAudit`, so callers write the audit row in the action's transaction. A trigger rejects updates, deletes and truncation. Actions are validated by format, not an enumerated list.
10. **No users table.** The identity provider is the directory; sessions and audit rows carry the identity they need.

## Options considered

### Roles: ordered roles (chosen), a permission matrix, or no roles

A per-action, per-app matrix needs its own configuration, UI and tests and starts to resemble the approval system ADR 0001 rules out. No roles would let anyone who can sign in cancel deployments and freeze production. Ordered roles cover look, report, operate and administer with one comparison.

### Providers: OIDC only, GitHub only, both at once, or one of either (chosen)

OIDC only excludes operators without an identity provider; GitHub only ignores the ones people already run. Both at once needs a chooser, account linking and a way to tell one provider's `admins` group from the other's. One provider keeps one group namespace.

### Sessions: signed stateless cookies, or server-side sessions (chosen)

Signed cookies need a key that is generated, mounted, rotated and shared across replicas, and cannot be revoked early. A database row costs one indexed lookup per request and makes sign-out and revocation immediate.

### Token administration: HTTP with a bootstrap admin, or CLI with database access (chosen)

HTTP-only needs a first credential (default password, setup wizard, token in the logs), each a known weakness. Anyone with the database URL already controls doorstep, so the CLI adds no new trust.

### Audit recorder: an `audit` package, inside `auth`, or a store method (chosen)

Adapters may not import each other, so locks or the engine calling into `auth` would break the dependency rules, and a separate package would only wrap the store. A store method satisfies a one-method port in each consumer and works on a transaction-bound store.

## Consequences

- `internal/auth` imports `core`, `store` and `github` (for GitHub sign-in); `auth -> github` is a documented exception to the adapter rules.
- The API and UI must wrap every handler that needs identity with `RequireRole` or `RequireRoleOrLogin`; a forgotten one is anonymous rather than broken, so their tests check the role of every route.
- `core.Actor.String()` (`user:oidc:<sub>`, `user:github:<id>`, `token:ci`, `cli:alice`, `system`) fills the `requested_by`, `owner` and `actor` columns without a schema change. A user's actor ID is `provider:subject`, never a username or login, which can change or be reused; the username is only a display name. GitHub role bindings name users by numeric ID (`id:583231`) for the same reason.
- A role or group change takes effect at the next sign-in; the session lifetime bounds staleness. `doorstep session revoke` ends sessions early and records a `session.revoke` audit row.
- GitHub team rules with GitHub App credentials need the App's *Members: read* permission; an OAuth App avoids widening the deploying App.
- Every action that changes state records its audit row inside the action's transaction and is wrapped in `RequireRole`. A delegated merge changes state at GitHub, so it records one row before the merge, without which it does not merge, and one after it ([ADR 0029](0029-an-allowlisted-approver-can-merge-into-a-promoted-app-s-source-branch.md)).
- Audit rows are kept forever; retention would be a deliberate migration.
- An identity provider outage stops sign-in, not deploys or token access.
