# Haven

A cloud for small software: a safe home for the tools people build with coding agents. One command gives an app a URL, a login wall and a share button, so a team can use it as easily as a shared document. Every app is treated as untrusted code and runs isolated.

> Status: **M1, deploy one app on one machine.** `haven deploy` builds and runs static sites, Flask, FastAPI and Node apps, swaps releases without downtime, and restarts crashed apps. Login and sharing (M2) come next. See the [milestones](docs/design.md#milestones).

## Try it

Requires Go 1.24+ and Python 3 (for Python apps).

```bash
make test     # unit and integration tests, with the race detector
make dev      # builds, then runs the control plane (havend) and the router
```

In another terminal, deploy the example Flask app, or any folder with a Flask app or an `index.html`:

```bash
./bin/haven deploy examples/notes   # prints the build log, then http://notes.localhost:8080
./bin/haven apps                   # list apps
./bin/haven logs APP               # the app's output
./bin/haven delete APP
```

Open `http://APP.localhost:8080` in a browser (`*.localhost` always points at your own machine).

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
- **Uploads are untrusted:** archives are unpacked with path checks, no links, and size and file limits; `.env` files are never uploaded; apps get a short allow-list of environment variables.

## Layout

```
cmd/haven/              CLI for people and coding agents
cmd/havend/             control plane binary
cmd/router/             edge router binary
internal/controlplane/  API, deploy pipeline, reconciler, route publishing
internal/detect/        works out how to build and start an app
internal/archive/       packs uploads; unpacks them safely
internal/runtime/       starts, health-checks and stops app processes
internal/store/         state, saved atomically
internal/router/        routing table, reverse proxy, route watch
internal/version/       build version
deploy/             container images
docs/               design notes and architecture decision records
```

## Design

The design (architecture, security model, what is built from scratch and why, milestones) is in [docs/design.md](docs/design.md). Decisions are recorded as [ADRs](docs/adr/).

## Development

- `make check` runs formatting and vet; `make test` runs the tests; CI runs both, the race detector and an image build on every push.
- Every milestone ends with tests, a short design note, and a recorded demo.
