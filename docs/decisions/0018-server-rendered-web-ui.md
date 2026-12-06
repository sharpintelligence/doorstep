# 0018: Server-rendered web UI

- Status: Accepted
- Date: 2026-11-24

## Context

doorstep needs a UI for people away from a terminal: what each app runs, what is queued, who holds a lock, history with lineage and gate results, and buttons for deploy, cancel, rollback, unblock, lock and token administration. The architecture chose `html/template` and htmx vendored through `embed`, with no CDN and no JavaScript build. [ADR 0007](0007-authentication-and-roles.md) makes the authenticator the single enforcement point for sessions, roles and CSRF, with every route wrapped and tested. Pages show text doorstep does not control (gate messages and evidence, commit data, lock reasons). The audience is a homelab or small team, often on a home network, sometimes with JavaScript blocked.

## Decision

1. **`internal/web` contributes routes the way `auth` does.** `web.New(Options)` returns a handler whose `Routes()` map `serve` copies into the application routes, so the UI sits behind authentication, request logging and panic recovery like the API. It reads through small ports satisfied by existing types (`*store.Store`, `*queue.Queue`, `*locks.Service`, `*rollback.Service`, `*auth.Tokens`, the deploy service of [ADR 0019](0019-manual-deploys-and-cancellation.md)). No new configuration; the only new SQL is bulk reads so the overview shows every app in a fixed number of queries. The UI is always mounted.
2. **One route table drives registration and roles.** Each page and action is a `(pattern, role, handler)` row: pages need `viewer`, actions `deployer`, tokens `admin`, static files and the HTML 404 nothing. Every role route is wrapped in `RequireRoleOrLogin(viewer)` and then the UI's own check, which answers a signed-in user with too low a role with an HTML `403` instead of auth's JSON. An outer check handles anonymous htmx requests (`401` with `HX-Redirect` to sign-in, instead of a redirect the XHR would follow to the identity provider) and installations without a sign-in provider (an HTML `401` explaining why).
3. **CSRF stays with the authenticator.** Every POST form carries the session's token from `auth.CSRFToken`, sent in `hx-headers` for htmx. The UI has no CSRF mechanism of its own.
4. **HTML forms do the work; htmx only polls.** Actions are POST forms answered with `303` (post/redirect/get); errors re-render the page with the message at the proper status. The changing part of a page is a `#live` region htmx re-fetches from the same URL every 5 seconds and swaps with `hx-select`. The same response also refreshes, with `hx-select-oob` and an inner swap, the one-line status sentence under the page heading and the freeze strip shown on every page while a global lock is held. Both sit outside `#live`: the status sentence is the page's only `aria-live="polite"` region, and swapping its content rather than the element is what makes screen readers announce a change. No fragment endpoints, no `hx-boost`. Destructive actions sit in `<details>` (with a reason field where recorded) instead of JavaScript confirmations. State-dependent actions sit inside `#live`, and `app.js` skips a poll while a disclosure there is open or a field is in use, so rows never move under an open confirm button and typing is never lost. Success messages are fixed codes in the query string mapped to constant text; the one secret, a newly created API token, is rendered once in the POST response with `no-store`.
5. **A strict Content Security Policy.** `default-src 'none'`, scripts and styles only from `'self'`, `form-action 'self'`, `frame-ancestors 'none'`, no inline script or style, and htmx configured without eval, script tags or injected styles. With `html/template` escaping, this is the defence against hostile text in gate results. Evidence URLs become links only when absolute `http` or `https`.
6. **htmx 2.0 is vendored with a checksum.** The minified file, its licence and a `VERSIONS` record with its sha256 are committed; a unit test fails when they disagree. Static files are embedded and served with a content hash in the URL and immutable caching.

## Options considered

### A single-page app with a JSON API

Reuses the API, but needs a JavaScript toolchain, a bundler and a second dependency set to patch, and moves escaping and authorization decisions into the browser. Rejected for pages that are tables and forms.

### htmx fragments and `hx-boost` for every interaction

Fragment endpoints double the routes (each needing a role and tests) and can drift from their pages; `hx-boost` hides form posts behind XHR, complicating error statuses and the no-JavaScript path. Polling the full page and selecting one region costs one render per poll, trivial at this scale.

### A flash cookie for success messages

Needs its own cookie attributes and signing, duplicating `auth`, and lets user-controlled text reach the page. A fixed code carries only server-defined messages.

### Loading htmx from a CDN

Breaks offline installs, adds a third party to every page load and widens `script-src`. Vendoring with a checksum keeps what runs reviewable.

### Reusing auth's JSON `403` and redirects as they are

JSON is the wrong answer for a browser page, and an htmx poll that follows a redirect to an identity provider fails silently on the cross-origin hop, leaving a stale page that looks live.

## Consequences

- The UI works with JavaScript disabled; only live refresh and local time tooltips are lost. Times are rendered relative and absolute (UTC) in the HTML.
- Every new page or action is one row in the route table and must state its role; the table test fails until the expected role is added.
- A poll renders a full page, a few queries per app on the overview plus one lock read for the freeze strip, which bounds the UI to homelab scale.
- The UI needs a sign-in provider; API tokens deliberately do not open it.
- htmx updates are a manual, reviewed step ([CONTRIBUTING.md](../../CONTRIBUTING.md#vendored-htmx)).
