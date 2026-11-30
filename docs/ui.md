# Web UI

`doorstep serve` serves a server-rendered web UI on the main listener. It shows what each app runs, the queue, locks, deploy history with lineage and gate results, and the audit log. Deployers can deploy, cancel, roll back, block, unblock and lock from it. Every action is a plain HTML form; htmx only refreshes pages ([ADR 0018](decisions/0018-server-rendered-web-ui.md)).

## Signing in

The UI needs a sign-in provider (OIDC or GitHub, see [authentication.md](authentication.md#sign-in)) and `server.public_url`. Anonymous visitors are redirected to sign in and back. Without a provider every page answers `401`: API tokens work only for the API and CLI. The UI cannot be turned off; without sign-in nobody can use it.

## Pages

| Path | Shows |
| --- | --- |
| `/` | every app: running version, latest deployment, queued and running counts, app and global locks |
| `/apps/{app}` | running version and pin commit, queue in run order, active blocks, history 25 at a time (`?before=<id>` for older), and for deployers the deploy, rollback, block and lock forms |
| `/deployments/{id}` | summary, lineage, gate results with evidence, retry attempts, the newest 500 events, rollbacks and retries of it, and a cancel form while unfinished. Notifications link here |
| `/locks` | global and app locks, the 50 latest lock events, lock and unlock forms |
| `/audit` | the audit log, 50 a page, filterable by action and app |
| `/tokens` | API tokens: create and revoke (admins only) |

Commit links go to the GitHub web host derived from `github.api_url`: app commits to the source repository, pin commits and Argo CD revisions to the GitOps repository. There is no link into the Argo CD UI.

## Who may do what

| Action | Route | Role |
| --- | --- | --- |
| read every page except tokens | `GET /`, `/apps/{app}`, `/deployments/{id}`, `/locks`, `/audit` | `viewer` |
| deploy a commit | `POST /apps/{app}/deployments` | `deployer` |
| cancel a deployment | `POST /deployments/{id}/cancel` | `deployer` |
| roll back | `POST /apps/{app}/rollback` | `deployer` |
| block, unblock | `POST /apps/{app}/block`, `POST /apps/{app}/unblock` | `deployer` |
| lock, unlock an app | `POST /apps/{app}/lock`, `POST /apps/{app}/unlock` | `deployer` |
| take, release the global lock | `POST /locks/global`, `POST /locks/global/release` | `deployer` |
| list, create, revoke API tokens | `GET /tokens`, `POST /tokens`, `POST /tokens/{name}/revoke` | `admin` |
| static files | `GET /static/{file}` | none |

Too low a role gets an HTML `403` naming the role needed, and forms the user cannot use are hidden. Deploy and cancel exist only while the engine runs (at least one app configured).

Actions call the same services as the API, so validation, conflicts and audit rows are identical:

- **Deploy**: a full commit SHA on the app's branch, optional reason, Urgent box ([api.md](api.md#manual-deploys-and-cancellation)). A commit already queued or running opens that deployment.
- **Cancel**: optional reason. If the version was already pinned, the form warns that it stays pinned until a rollback or newer deploy replaces it.
- **Roll back**: to the previous good version, or "Roll back to this" on a successful history row. A form names the commit and digest first, so one click never queues a rollback. If it crosses a release flagged with database migrations, a confirmation page lists them first ([rollback.md](rollback.md#confirmation)).
- **Block**: a `sha256:` digest or full commit SHA and a required reason. Blocking deploys, cancels and rolls back nothing; it stops automatic deploys of that version. Blocking an already blocked version extends the block ([rollback.md](rollback.md#blocks)).
- **Lock**: reason required, optional expiry such as `2h` ([locks.md](locks.md#web-ui)). The owner is the signed-in user.
- **Unblock, unlock, release and revoke** act only on a confirm button inside a disclosure.
- **Tokens**: a new token is shown once, with `Cache-Control: no-store`, never in a URL or cookie. Audit rows carry `origin.via: ui`.

Success answers `303` to the result page with a fixed `?notice=` code. A refusal re-renders the page with the message and typed values: `400` invalid, `404` unknown app/deployment/commit, `409` blocked, not on the branch, already locked, rollback in progress or finished, `503` when GitHub or the database changed underneath and a retry may work.

## Retry attempts

When the engine retried a sync or recorded a diagnosis ([engine.md](engine.md#retry-before-rollback)), the deployment page shows an Attempts section: per attempt, "Attempt N of M", the verdict (`version`, `configuration`, `transient`, `unknown`), the summary, the Argo CD result and what happened next (retry delay, or the final decision with a "rollback eligible" badge), plus findings (signal, node, pods, reason, exit code), nodes and evidence. If pod diagnostics were off, it says only Argo CD messages were used.

## Live refresh

The overview, app pages, running deployments and the locks page refresh their `<div id="live">` region every 5 s by re-fetching the whole page and swapping only that region, so a poll and a reload never disagree. A finished deployment stops polling. Polling pauses while a disclosure in the region is open, a field has focus or holds text, so rows never move under a confirm button. When the session expires a poll redirects to sign-in. Polls are logged at `debug`.

Everything works without JavaScript; only live refresh and local-time tooltips are lost.

## Accessibility

Times are `<time>` elements in UTC with a relative label and a local-time tooltip. States are text badges, never colour alone. Tables have captions and header scopes, inputs have labels, there is a skip link and visible focus, and the theme follows `prefers-color-scheme`. The live region is not an ARIA live region, so screen readers are not interrupted every 5 s; notices use `role="status"` and errors `role="alert"`.

## Security

- Every page: `Content-Security-Policy: default-src 'none'; script-src 'self'; style-src 'self'; img-src 'self' data:; connect-src 'self'; form-action 'self'; base-uri 'none'; frame-ancestors 'none'`, `X-Content-Type-Options: nosniff`, `X-Frame-Options: DENY`, `Referrer-Policy: same-origin`, `Cache-Control: no-store`. No inline script or style; a test fails if one appears.
- htmx runs with `allowEval` and `allowScriptTags` off, `selfRequestsOnly` on, no injected styles and no history cache.
- `html/template` escapes everything. Gate messages, evidence, commit data, lock reasons, audit details and pod diagnoses are shown as text. Only evidence `logs_url` and `url` become links, and only as absolute `http(s)` URLs without credentials.
- CSRF: every form carries the session's token and cross-origin posts are refused ([authentication.md](authentication.md#csrf-protection)). A stale token gets an HTML `403` saying nothing changed and to reload. Tests check every `POST` form has the token.
- Form bodies are limited to 1 MiB.

## Static files and vendored htmx

`internal/web/static` (`app.css`, `app.js`, `htmx.min.js`) is embedded and served at `/static/{file}?v=<12-hex sha256>`; the current hash is cached for a year, anything else is `no-cache` with an `ETag`.

### Vendored htmx

htmx (currently 2.0.11) is vendored, not loaded from a CDN, so the UI works offline. `static/VERSIONS` records its version, licence (0BSD, `static/htmx.LICENSE`), source and sha256; `TestVendoredFilesMatchVersions` fails if they disagree.

To update:

1. Download the npm tarball of the new 2.0.x release, check it against the registry's `integrity`, and extract `package/dist/htmx.min.js` and `package/LICENSE`.
2. Replace `internal/web/static/htmx.min.js` and `htmx.LICENSE`, and update version, source URL and `sha256sum` in `static/VERSIONS`.
3. Read the release notes for changes to configuration keys, `hx-select`, `hx-trigger="every"` and `HX-Redirect`, then run `just check`.

## Limitations

- Every poll renders the whole page; fine for a homelab, not built for hundreds of apps.
- One environment per app; no environment switcher.
- No Argo CD UI links and no log streaming; evidence links lead to external logs.
