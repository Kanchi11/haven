# ADR 0004: Login at the edge, and Zanzibar-style permissions

- **Status:** accepted
- **Date:** 2026-12-16

## Context

M2 puts a login wall in front of every app and lets owners share apps like a Google Doc: with a person, a whole email domain, everyone signed in, or a group. Apps are untrusted code written by coding agents, so they must not handle login themselves, and each app lives on its own hostname (`notes.localhost`).

## Decisions

### Where login happens: the router

| Option | For | Against |
| --- | --- | --- |
| Each app implements login | Nothing to build | Agent-written apps get it wrong; no single place to revoke |
| **The edge router checks every request** (what Google's Identity-Aware Proxy and Cloudflare Access do) | Apps need no auth code; one place to enforce and revoke | The router must be fast and correct |

The router passes the signed-in user to the app in `X-Haven-User`, after removing every spelling of that header a client sent, including `X_Haven_User`, which Python's WSGI servers treat as the same header.

### Carrying a login to each app's hostname

Cookies cannot be shared safely across `notes.localhost` and `wiki.localhost`. Sign-in happens once on `login.<domain>`; each app gets its own session through a **one-time code**: a signed token, valid for one minute, for exactly one hostname, refused if replayed. Sessions are signed with HMAC-SHA256 (no database lookup per request), scoped to one host, `HttpOnly` and `SameSite=Lax`. Return addresses are checked against the app domain, scheme and port, so the login host is not an open redirect.

### Sign-in provider: OpenID Connect, written on the standard library

Authorization code flow with PKCE, `state` (against login CSRF) and `nonce` (against replay). ID tokens are verified against the provider's published keys, refetched on rotation at most once a minute. Only RS256 is accepted, which closes the `alg: none` and HS256 key-confusion attacks. Issuer, audience (with `azp` for several audiences), expiry, issue time and a verified email are checked. The client secret is read from an environment variable, never a flag (flags show in `ps`). For local development, `--dev-login` signs in by email without a password, only from this machine.

### The CLI

`haven login` uses the loopback redirect of RFC 8252: the CLI listens on `127.0.0.1`, opens the sign-in page, and the browser returns a token after a confirmation click (so a malicious page cannot mint tokens silently). Tokens are stored as SHA-256 hashes on the server and in a `0600` file on the client. `HAVEN_TOKEN` serves CI and agents.

### Permissions: relation tuples, as in Google's Zanzibar

| Option | For | Against |
| --- | --- | --- |
| A `role` column per user per app | Simple | No groups, domains or "anyone"; every feature is a schema change |
| Policy language (OPA, Cedar) | Expressive | Policies over data the engine must be fed; overkill now |
| **Relation tuples with a schema** (Zanzibar; SpiceDB, OpenFGA) | Groups in groups, domains and inheritance as data; explainable answers; the industry model for sharing | A graph walk per check |

Permissions are facts like `app:notes#viewer@group:eng#member`. The schema says `view = owner ∪ editor ∪ viewer`, `deploy = owner ∪ editor`, `share = owner`. Checks walk the graph depth-first with memoisation, a cycle guard and a depth limit of 32 that fails closed. A user's direct grant is found by key in O(1), and only group and domain grants are scanned, which took a check through ten levels of 1,000-member groups from 1.6 ms to 13 µs. Writes are validated against the schema; an app always keeps an owner. Callers who cannot view an app get 404, so app names do not leak.

### Revocation is immediate

The router caches permission answers for 30 seconds, but every permission change publishes a new routes version, and the router drops its cache on every routes update. A revoked user is shut out within milliseconds (0.3 s in the end-to-end test).

## Consequences

- Apps get identity for free and cannot be reached unsigned.
- Known limits: sessions are valid until expiry (12 hours) after sign-out on another device; a revocation list or shorter sessions with refresh come with M6. Groups exist in the engine but have no CLI yet. Dev login must never run on a shared machine.
