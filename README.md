# Haven

A cloud for small software: a safe home for the tools people build with coding agents. One command gives an app a URL, a login wall and a share button, so a team can use it as easily as a shared document. Every app is treated as untrusted code and runs isolated.

**What this project is.** A from-scratch platform in the style of Vercel, Cloud Run or Heroku, built to learn and demonstrate how such systems work underneath: a scheduler and failure detection across machines, a load-balancing reverse proxy, sign-in and permissions, encryption, a log store, scale to zero, a web console, and the tests and design records behind each. It does not try to replace those products. Where it aims to stand apart is safety for software that AI agents write and use (see the [roadmap](docs/design.md#milestones)). Every design choice is recorded with its reasons in [docs/adr](docs/adr), and the numbers quoted here were measured.

> Status: **M5 in progress: many machines.** Apps run on node agents across machines, as several copies behind a load-balancing router; when a machine dies, its apps move, and in the test 400 requests during a machine's death all succeeded. Idle apps sleep and wake on the next request (a Flask app answers about 0.2 s after waking). Before it: a React and TypeScript console (M4); storage, encrypted secrets and a log store built from scratch (M3); a login wall with Google-Doc-style sharing (M2); one-command deploys with zero-downtime releases (M1). See the [milestones](docs/design.md#milestones).

## Try it

Requires Go 1.24+, Node 22 (for the console) and Python 3 (for Python apps).

```bash
make test     # Go unit and integration tests, with the race detector
make web      # builds the console once
make dev      # runs the control plane (havend), one node agent and the router, with password-less dev sign-in
make e2e      # end-to-end tests in Chrome against a real Haven
```

In another terminal:

```bash
./bin/haven login --dev kay@example.com
./bin/haven deploy examples/notes      # prints the build log, then http://notes.localhost:8080
./bin/haven share notes sam@example.com
./bin/haven access notes
```

Open **`http://console.localhost:8080`** for the dashboard: your apps, releases and build logs, live logs, sharing, secrets and the audit trail.

Open `http://notes.localhost:8080` in Chrome and sign in as `sam@example.com`: you are in, and every note you add records that it was you. Sign in as anyone else: no access. `haven unshare notes sam@example.com` locks Sam out again at once. Redeploy: the notes are still there.

| Command | |
| --- | --- |
| `haven login` | sign in through your browser (`--dev EMAIL` with dev sign-in) |
| `haven deploy [folder]` | deploy; the first deploy of a name makes you its owner |
| `haven share APP WHO [--role viewer\|editor\|owner]` | WHO is `sam@x.com`, `@x.com` (a whole domain), or `anyone` (everyone signed in) |
| `haven unshare APP WHO`, `haven access APP` | take access away; list who has it |
| `haven logs APP [-f] [--since 10m] [--grep TEXT]` | the app's output; `-f` follows live |
| `haven secrets set APP NAME=VALUE`, `haven secrets APP` | encrypted secrets, given to the app as environment variables; values are write-only |
| `haven audit APP` | who deployed, shared and changed what |
| `haven scale APP N`, `haven nodes` | run N copies spread over the machines; list the machines |
| `haven sleep APP [--after 30m\|--never]`, `haven wake APP` | put an app to sleep now, or set how long it may sit idle; wake it |
| `haven autoscale APP --min 1 --max 5 --target 50` | copies follow traffic: about 50 requests/s per copy ([ADR 0010](docs/adr/0010-autoscaling.md)) |
| `haven canary APP --steps 10,50 --bake 60s` | new releases get 10%, then 50% of requests first, and roll back on their own if they fail more often than the serving release ([ADR 0011](docs/adr/0011-canary-deploys.md)) |
| `haven metrics APP` | requests/s, failure rate, p50/p95/p99 and SLO status; the console's Metrics tab charts them ([ADR 0012](docs/adr/0012-metrics-slos-and-alerts.md)) |
| `haven slo APP --availability 99.5 --latency 500ms` | set the app's objectives; burn-rate alerts fire when the error budget is spent too fast |
| `haven apps`, `haven delete APP` | |

**Add a machine:** in another terminal, `./bin/haven-agent --name node-2 --data /tmp/haven-node-2`. Then `haven scale notes 2` puts one copy on each; stop a machine with Ctrl-C and watch `haven nodes` and the console move its copy.

Every app gets `X-Haven-User` (who is signed in), `HAVEN_DATA_DIR` (a folder kept across redeploys) and `HAVEN_SQLITE_PATH` (a database file in it). See [examples/notes](examples/notes/app.py).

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
- **A log store built from scratch** ([ADR 0005](docs/adr/0005-app-services.md)): segmented append-only files with checksummed records, crash recovery, a sparse time index (the last minute of 200,000 lines in 40 µs) and live following over server-sent events. Secret values are redacted before anything is stored.
- **Envelope encryption for secrets:** a data key per app, wrapped by a master key, AES-256-GCM bound to the app and name.
- **The console is a backend-for-frontend at the edge** ([ADR 0006](docs/adr/0006-web-console.md)): the router forwards its API calls on behalf of the signed-in user, so no token reaches the browser. Strict Content-Security-Policy (no inline scripts, enforced by an end-to-end test), a CSRF header on every change, and untrusted data rendered only as text.
- **Many machines** ([ADR 0007](docs/adr/0007-many-machines.md)): a node agent on each machine runs apps; a scheduler places copies (spread first, then best-fit bin packing); heartbeats and leases detect dead machines and move their apps; releases are artifacts named by their SHA-256; rollouts start new copies next to old ones. A restarted control plane adopts running apps instead of restarting them, and a restarted agent reaps whatever a crashed one left running.
- **Scale to zero** ([ADR 0008](docs/adr/0008-scale-to-zero.md)): apps with no requests for 15 minutes sleep and free their memory. The next request is held at the router (after the login check, so strangers cannot wake anything) while one wake call starts a copy, then goes through.
- **Load balancing and rate limits:** power-of-two-choices balancing, outlier ejection, retries only when they cannot repeat a side effect, and token-bucket limits per user and app.
- **Uploads are untrusted:** archives are unpacked with path checks, no links, and size and file limits; `.env` files are never uploaded; apps get a short allow-list of environment variables.

## Layout

```
web/                    the console: React, TypeScript, Vite; Vitest and Playwright tests
cmd/haven/              CLI for people and coding agents
cmd/havend/             control plane binary
cmd/haven-agent/        node agent binary
cmd/router/             edge router binary
internal/controlplane/  API, deploy pipeline, scheduler, node API, route publishing, access and tokens
internal/detect/        works out how to build and start an app
internal/agent/         node agent: runs assigned app copies, heartbeats, ships logs
internal/agentapi/      messages between the control plane and agents
internal/archive/       packs uploads; unpacks them safely
internal/auth/          signed sessions and codes, shared secrets, OpenID Connect client
internal/authz/         Zanzibar-style permission engine
internal/ratelimit/     token-bucket rate limiter
internal/logstore/      append-only log store (app logs and audit)
internal/vault/         envelope encryption for secrets
internal/runtime/       starts, health-checks and stops app processes
internal/store/         state, saved atomically
internal/router/        routing table, reverse proxy, route watch, login wall, console host
internal/version/       build version
deploy/             container images
docs/               design notes and architecture decision records
```

## Design

The design (architecture, security model, what is built from scratch and why, milestones) is in [docs/design.md](docs/design.md). Decisions are recorded as [ADRs](docs/adr/).

## Development

- `make check` runs formatting and vet; `make test` runs the tests; CI runs both, the race detector and an image build on every push.
- Every milestone ends with tests, a short design note, and a recorded demo.
