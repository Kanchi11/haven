# ADR 0006: The web console

- **Status:** accepted (supersedes the "Next.js" line in the design doc)
- **Date:** 2026-12-16

## Context

M4 adds a dashboard: apps, releases and build logs, live logs, sharing, secrets and the audit trail. It is the most privileged page in Haven (it can share apps and set secrets), so it must be hard to attack, and it must use the same permission checks as the CLI.

## Decisions

### Framework: React and TypeScript built with Vite, not Next.js

| Option | For | Against |
| --- | --- | --- |
| Next.js | Popular; server rendering | Its static export puts inline scripts in every page, which rules out a strict Content-Security-Policy without nonces, and nonces need a Node server; server rendering buys nothing behind a login wall |
| **Vite + React + TypeScript (single-page app)** | Builds to plain files with no inline code; strict CSP; served by the Go router with no Node in production | Client-side routing to set up by hand (React Router) |

The build output is one script and one stylesheet with content-hashed names (cached forever); `index.html` is never cached.

### Backend-for-frontend at the edge

The console lives at `console.<domain>`, behind the same login wall as every app. The router forwards `/api/*` to the control plane with its internal token and `X-Haven-On-Behalf-Of: <user>`. The control plane believes that header only together with the internal token, and then treats the call as that user, with that user's permissions and none of the router's. So no API token ever reaches the browser, a stolen page cannot call internal endpoints (the console refuses `/api/v1/routes`, `/check`, `/tokens`, `/dev/`), and the browser's cookies are never forwarded. Every spelling of the identity headers a browser sends is removed.

### Browser defences

- **CSRF:** session cookies are `SameSite=Lax`, and every state-changing API call must carry `X-Haven-CSRF: 1`. Another site cannot add a custom header to a cross-site request without a CORS preflight, which the console never approves.
- **Content-Security-Policy:** `script-src 'self'`, `connect-src 'self'`, `frame-ancestors 'none'`, `base-uri 'none'`, `object-src 'none'`. The end-to-end test fails on any CSP violation in the browser console.
- **XSS:** untrusted data (app names, emails, log lines) is only rendered as text; a lint rule forbids `dangerouslySetInnerHTML`; links from the API are clickable only if they are `http(s)`.
- Secret values are typed into password fields with autofill off, cleared after saving, and never shown.

### Live logs

Server-sent events over the existing logs API. `EventSource` reconnects by itself and resumes from the last event ID; the router streams without buffering. The view keeps the last 2,000 lines and follows the bottom unless the reader scrolls up.

### Testing

- Unit and component tests (Vitest, Testing Library): the CSRF header, escaping of hostile names, `javascript:` links, the last-owner rule, secrets cleared after saving, and a slow earlier request never overwriting a newer one.
- End to end (Playwright, real Chrome, a real Haven started by the test): an owner shares, sets a secret, follows logs and reads the audit; a viewer sees the app but not its controls; a stranger sees nothing.
- CI runs typecheck, lint, unit tests, the build and the end-to-end tests on every push.
