# 0018: Server-rendered web UI

- Status: Accepted
- Date: 2026-12-06

## Context

doorstep needs a UI for people away from a terminal: what each app runs, what is queued, who holds a lock, history with lineage and gate results, and buttons for deploy, cancel, rollback, unblock, lock and token administration. The architecture chose `html/template` and htmx vendored through `embed`, with no CDN and no JavaScript build. [ADR 0007](0007-authentication-and-roles.md) makes the authenticator the single enforcement point for sessions, roles and CSRF, with every route wrapped and tested. Pages show text doorstep does not control (gate messages and evidence, commit data, lock reasons). The audience is a homelab or small team, often on a home network, sometimes with JavaScript blocked, and often on a phone. People check it in a dark room as often as at a desk, some use a screen reader or only a keyboard, and some cannot tell red from green. The strict Content Security Policy below rules out inline styles and scripts, third-party fonts and anything loaded from a CDN, so the look has to come from one stylesheet and markup the server renders.

## Decision

1. **`internal/web` contributes routes the way `auth` does.** `web.New(Options)` returns a handler whose `Routes()` map `serve` copies into the application routes, so the UI sits behind authentication, request logging and panic recovery like the API. It reads through small ports satisfied by existing types (`*store.Store`, `*queue.Queue`, `*locks.Service`, `*rollback.Service`, `*auth.Tokens`, the deploy service of [ADR 0019](0019-manual-deploys-and-cancellation.md)). No new configuration; the only new SQL is bulk reads so the overview shows every app in a fixed number of queries. The UI is always mounted.
2. **One route table drives registration and roles.** Each page and action is a `(pattern, role, handler)` row: pages need `viewer`, actions `deployer`, tokens `admin`, static files and the HTML 404 nothing. Every role route is wrapped in `RequireRoleOrLogin(viewer)` and then the UI's own check, which answers a signed-in user with too low a role with an HTML `403` instead of auth's JSON. An outer check handles anonymous htmx requests (`401` with `HX-Redirect` to sign-in, instead of a redirect the XHR would follow to the identity provider) and installations without a sign-in provider (an HTML `401` explaining why).
3. **CSRF stays with the authenticator.** Every POST form carries the session's token from `auth.CSRFToken`, sent in `hx-headers` for htmx. The UI has no CSRF mechanism of its own.
4. **HTML forms do the work; htmx only polls.** Actions are POST forms answered with `303` (post/redirect/get); errors re-render the page with the message at the proper status. The changing part of a page is a `#live` region htmx re-fetches from the same URL every 5 seconds and swaps with `hx-select`. The same response also refreshes, with `hx-select-oob` and an inner swap, the one-line status sentence under the page heading and the freeze strip shown on every page while a global lock is held. Both sit outside `#live`: the status sentence is the page's only `aria-live="polite"` region, and swapping its content rather than the element is what makes screen readers announce a change. No fragment endpoints, no `hx-boost`. Destructive actions sit in native `<details>` (with a reason field where recorded) instead of JavaScript confirmations. Success messages are fixed codes in the query string mapped to constant text; the one secret, a newly created API token, is rendered once in the POST response with `no-store`. A failed action re-renders the page with the message at the top (`role="alert"`, `id="form-error"`); the failed form stays open with what was typed, and its first field points at the message with `aria-describedby`. The link marks which form the message belongs to, whether the error concerns that field, another field or the state the form acted on; an action without fields (unblock, unlock, release) has only the message.
5. **Polling never moves controls under the pointer.** Two placements keep that true:
   - **Inside `#live`:** controls whose existence depends on live state: cancel on a deployment, freeze, release, unlock and unblock on the locks page, unblock on an app's blocked versions. They appear and disappear with the state they act on. `app.js` skips a poll while a `<details>` inside `#live` is open or one of its fields has focus or a value, so an open confirm button never moves and typing is never lost. That pause is a cost: the region stops refreshing until the disclosure closes. Pages keep other disclosures out of `#live` for that reason; only the gate evidence disclosure on the deployment page remains, and opening it pauses polling too.
   - **Outside `#live`:** the app page's Operate rail (deploy, roll back, lock or unlock, block). It is rendered once per page load and polling never touches it, so a half-filled form there survives any number of refreshes. A rail control can therefore be stale: the server stays authoritative and re-checks every action against current state, answering one that no longer applies (unlocking an app someone else already unlocked, rolling back with nothing to roll back to) with the error re-render above.
6. **One visual system from design tokens.** A single stylesheet defines colours, type, spacing, radii, control height and minimum target sizes as CSS custom properties, and rules take those values from them. Dark mode is the same tokens overridden under `prefers-color-scheme: dark`; there is no theme toggle. Fonts are the platform's system stacks (`system-ui` and `ui-monospace`), never downloaded. Icons are a sprite of SVG `<symbol>`s rendered inline once per page and referenced by id from `<use>` elements, always `aria-hidden`. State is shown as a chip: an icon, the state word and a tinted background, with one colour role per meaning (ok, fail, run, wait, neutral, lock, skip), so nothing depends on colour alone. A unit test checks every token pair used for text (4.5:1) and every border and focus ring (3:1) in both themes.
7. **Accessibility is part of the page contract.** Every page has a skip link to `<main>`, uniquely named landmarks, exactly one `h1` and no skipped heading levels, a label for every field, no positive `tabindex`, captions and `scope` on every table, and keyboard-focusable scroll regions for wide tables. Focus is always visible as an accent outline. Interactive targets are at least `--target-min` (32px) high in tables and lists and `--target-touch` (44px) for form controls on phones and touch screens. Under `prefers-reduced-motion` animations and transitions stop. The status sentence (decision 4) is the only polite live region. Rendering tests check the skip link, headings, labels, `tabindex`, table captions and `scope`, landmark names, aria references and icon hiding on every page; a stylesheet test keeps the focus, motion and target rules and token values in place; rendered sizes are not measured by the tests.
8. **A strict Content Security Policy.** `default-src 'none'`, scripts and styles only from `'self'`, `form-action 'self'`, `frame-ancestors 'none'`, no inline script or style, and htmx configured without eval, script tags or injected styles. With `html/template` escaping, this is the defence against hostile text in gate results. Evidence URLs become links only when absolute `http` or `https`.
9. **htmx 2.0 is vendored with a checksum.** The minified file, its licence and a `VERSIONS` record with its sha256 are committed; a unit test fails when they disagree. Static files are embedded and served with a content hash in the URL and immutable caching.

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

### A theme toggle

Lets someone choose a theme the operating system does not use. It needs the choice stored somewhere (a cookie the server reads, or `localStorage` and a script that runs before first paint to avoid a flash of the wrong theme, which the CSP forbids inline), plus a control on every page and a third state to test. Following `prefers-color-scheme` costs nothing and matches the device.

### Web fonts

Give one look on every platform. They add files to serve, a `font-src` to the policy, bytes on every first load over a home connection and a flash of fallback text. System fonts are already tuned for each screen.

### An icon font or separate SVG files

An icon font is read out by screen readers unless every glyph is hidden, renders as boxes when it fails to load and cannot take two colours. Separate SVG files or an external sprite cost requests and cross-document `<use>` support. An inline sprite is a few kilobytes in a page that is already one request.

### Colour-only status badges

Compact, but unreadable to people who cannot tell the colours apart and ambiguous in a dark theme. The chip keeps the colour as a hint and the word as the meaning.

### Moving every action outside `#live`

Polling would never pause, but a cancel or unlock button would stay on screen after the deployment finished or the lock was released, inviting a click that can only fail. Controls that exist only in a given state stay with the state.

## Consequences

- The UI works with JavaScript disabled; only live refresh and local time tooltips are lost. Times are rendered relative and absolute (UTC) in the HTML.
- Opening a disclosure inside `#live` freezes that region until it is closed; pages keep disclosures out of `#live` unless the control depends on live state.
- The Operate rail can show an action that no longer applies until the next page load; the server refuses it with an explanation rather than the page hiding it.
- Colours, spacing and control sizes change in one place, and both themes change with them; a new colour must pass the contrast test in both. Theme follows the device, with no way to override it per site.
- New pages must pass the accessibility rendering tests before they merge.
- Every new page or action is one row in the route table and must state its role; the table test fails until the expected role is added.
- A poll renders a full page, a few queries per app on the overview plus one lock read for the freeze strip, which bounds the UI to homelab scale.
- The UI needs a sign-in provider; API tokens deliberately do not open it.
- htmx updates are a manual, reviewed step ([CONTRIBUTING.md](../../CONTRIBUTING.md#vendored-htmx)).
