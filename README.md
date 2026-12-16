# Haven

A cloud for small software: a safe home for the tools people build with coding agents. One command gives an app a URL, a login wall and a share button, so a team can use it as easily as a shared document. Every app is treated as untrusted code and runs isolated.

> Status: **M2, login and sharing.** Every app sits behind a login wall; owners share apps like a Google Doc, with a person, a whole email domain or everyone signed in. M1 gave `haven deploy` with zero-downtime releases and crash restarts. App databases and storage (M3) come next. See the [milestones](docs/design.md#milestones).

## Try it

Requires Go 1.24+ and Python 3 (for Python apps).

```bash
make test     # unit and integration tests, with the race detector
make dev      # runs the control plane (havend) and the router, with password-less dev sign-in
```

In another terminal:

```bash
./bin/haven login --dev kay@example.com
./bin/haven deploy examples/notes      # prints the build log, then http://notes.localhost:8080
./bin/haven share notes sam@example.com
./bin/haven access notes
```

Open `http://notes.localhost:8080` in Chrome and sign in as `sam@example.com`: you are in. Sign in as anyone else: no access. `haven unshare notes sam@example.com` locks Sam out again at once.

| Command | |
| --- | --- |
| `haven login` | sign in through your browser (`--dev EMAIL` with dev sign-in) |
| `haven deploy [folder]` | deploy; the first deploy of a name makes you its owner |
| `haven share APP WHO [--role viewer\|editor\|owner]` | WHO is `sam@x.com`, `@x.com` (a whole domain), or `anyone` (everyone signed in) |
| `haven unshare APP WHO`, `haven access APP` | take access away; list who has it |
| `haven apps`, `haven logs APP`, `haven delete APP` | |

### Sign in with Google instead of dev sign-in

1. In Google Cloud Console → APIs & Services → Credentials, create an **OAuth client ID** of type *Web application* (free), with redirect URI `http://login.localhost:8080/oidc/callback`.
2. Run the router with the provider instead of `--dev-login`:

```bash
export HAVEN_OIDC_CLIENT_SECRET=...   # from the console; never pass it as a flag
./bin/havend &
./bin/router --control-plane http://127.0.0.1:8090 \
  --oidc-issuer https://accounts.google.com --oidc-client-id YOUR_CLIENT_ID
./bin/haven login                     # opens your browser
```

Any OpenID Connect provider works the same way.

How an app is started is detected from its files, like buildpacks: `index.html` → static site; `requirements.txt` with a Flask or FastAPI app → a virtualenv and the app server; `package.json` → `npm ci` and `npm start`. A `Procfile` with a `web:` line overrides the guess. The app must listen on `$PORT`.

## How it works

```
haven deploy ──upload──▶ havend (control plane)          router :8080
                          │ unpack safely, detect,          ▲  │
                          │ build, start, health check      │  │ proxies by hostname
                          │ swap release, publish route ────┘  ▼
                          └ reconciler: restart crashed apps   your app on 127.0.0.1:PORT
```

- **Desired state and a reconciler** ([ADR 0002](docs/adr/0002-desired-state-and-reconciliation.md)): the store says which release each app should run; a loop keeps reality matching it, restarting crashes with exponential backoff.
- **Zero-downtime deploys:** the new release must answer HTTP before traffic moves; the old one stops 2 seconds later. A failed deploy never touches the live release.
- **Route watch** ([ADR 0003](docs/adr/0003-routes-by-long-poll-watch.md)): the router long-polls the control plane, gets changes in milliseconds, and keeps serving if the control plane is down.
- **Login at the edge** ([ADR 0004](docs/adr/0004-login-at-the-edge-and-zanzibar-permissions.md)): the router checks every request; apps receive the user in `X-Haven-User` and need no login code. Sign-in is OpenID Connect with PKCE, written on the standard library, with tests for the known token attacks.
- **Zanzibar-style permissions:** sharing is stored as relation tuples (`app:notes#viewer@domain:example.com`), so groups, domains and "anyone" are data, not code. Checks are cycle-safe, fail closed, and run in microseconds.
- **Uploads are untrusted:** archives are unpacked with path checks, no links, and size and file limits; `.env` files are never uploaded; apps get a short allow-list of environment variables.

## Layout

```
cmd/haven/              CLI for people and coding agents
cmd/havend/             control plane binary
cmd/router/             edge router binary
internal/controlplane/  API, deploy pipeline, reconciler, route publishing, access and tokens
internal/detect/        works out how to build and start an app
internal/archive/       packs uploads; unpacks them safely
internal/auth/          signed sessions and codes, shared secrets, OpenID Connect client
internal/authz/         Zanzibar-style permission engine
internal/runtime/       starts, health-checks and stops app processes
internal/store/         state, saved atomically
internal/router/        routing table, reverse proxy, route watch, login wall
internal/version/       build version
deploy/             container images
docs/               design notes and architecture decision records
```

## Design

The design (architecture, security model, what is built from scratch and why, milestones) is in [docs/design.md](docs/design.md). Decisions are recorded as [ADRs](docs/adr/).

## Development

- `make check` runs formatting and vet; `make test` runs the tests; CI runs both, the race detector and an image build on every push.
- Every milestone ends with tests, a short design note, and a recorded demo.
