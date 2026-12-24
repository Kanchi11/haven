# Haven

A cloud for small software: a safe home for the tools people build with coding agents. One command gives an app a URL, a login wall and a share button, so a team can use it as easily as a shared document. Every app is treated as untrusted code and runs isolated.

**What this project is.** A from-scratch platform in the style of Vercel, Cloud Run or Heroku, built to learn and demonstrate how such systems work underneath: a scheduler and failure detection across machines, a load-balancing reverse proxy, sign-in and permissions, encryption, a log store, scale to zero, a web console, and the tests and design records behind each. It does not try to replace those products. Where it aims to stand apart is safety for software that AI agents write and use (see the [roadmap](docs/design.md#milestones)). Every design choice is recorded with its reasons in [docs/adr](docs/adr), and the numbers quoted here were measured. To pick up the work where it stopped, start with [docs/HANDOFF.md](docs/HANDOFF.md).

> **Status:** live on AWS since 22 December 2026, milestones M0 to M8 built and tested (see the [milestones](docs/design.md#milestones)). Highlights, each measured:
>
> - **Isolation:** every app is its own user, in its own namespaces, network and read-only root. It can make outgoing connections only to hosts on its allow list ([ADR 0014](docs/adr/0014-app-isolation.md), [0019](docs/adr/0019-egress-allow-lists-and-scans.md)).
> - **Containers from the specs:** stock Docker Hub images (including `nginx:alpine`) run unprivileged ([ADR 0015](docs/adr/0015-container-images.md)).
> - **Staying up:** the leader is elected through Postgres, deploys survive failover, routers cache at the edge, and canaries roll back on their own ([ADR 0009](docs/adr/0009-postgres-and-leader-election.md), [0011](docs/adr/0011-canary-deploys.md), [0016](docs/adr/0016-deploy-queue-and-edge-cache.md)).
> - **Kubernetes and AWS:** a Helm chart tested on kind by killing its leader, and an AWS stack with Auto Scaling, load balancers and RDS ([ADR 0018](docs/adr/0018-kubernetes-and-ha-aws.md)).
> - **For AI agents:** an MCP server, so coding agents deploy and share apps, and an MCP gateway against tool poisoning, measured on MCPTox ([ADR 0017](docs/adr/0017-mcp-gateway.md)).
> - **When things break:** `haven why` diagnoses failures from the logs ([ADR 0020](docs/adr/0020-diagnosis-provenance-and-gvisor.md)).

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

Open **`http://console.localhost:8080`** for the dashboard: your apps at a glance, the machines and how full they are, and for each app its releases and build logs, copies, sleep and scale controls, metrics, live logs, sharing, secrets and the audit trail.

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
| `haven deploy --image IMAGE --name APP` | run a container image from a public registry: pinned to its digest, verified, run isolated ([ADR 0015](docs/adr/0015-container-images.md)) |
| `haven deploy --image IMAGE --name APP --scratch /var/cache/x` | give folders of the image an empty writable folder on every start, for images that write outside `/tmp` and `/data` |
| `haven egress APP --allow api.openai.com` | let the app reach these hosts over HTTPS, and nothing else ([ADR 0019](docs/adr/0019-egress-allow-lists-and-scans.md)) |
| `haven why APP` | what is wrong with a failing app, the log line that shows it, and the fix |
| `haven token` | your API token, for scripts: `curl -H "Authorization: Bearer $(haven token)" https://APP.<domain>` |
| `haven mcp` | an MCP server for coding agents: `claude mcp add haven -- haven mcp` |
| `haven apps`, `haven delete APP` | |

**Add a machine:** in another terminal, `./bin/haven-agent --name node-2 --data /tmp/haven-node-2`. Then `haven scale notes 2` puts one copy on each; stop a machine with Ctrl-C and watch `haven nodes` and the console move its copy.

Every app gets `X-Haven-User` (who is signed in), `HAVEN_DATA_DIR` (a folder kept across redeploys) and `HAVEN_SQLITE_PATH` (a database file in it). See [examples/notes](examples/notes/app.py).

### Sign in with a real provider instead of dev sign-in

1. Create an OpenID Connect application with redirect URI `http://login.localhost:8080/oidc/callback` and the scopes `openid email`. On GitLab.com (free, no card): avatar → Edit profile → Access → Applications. Google, Microsoft and others work the same way.
2. Run the router with the provider instead of `--dev-login`:

```bash
export HAVEN_OIDC_CLIENT_SECRET=...   # from the provider; never pass it as a flag
./bin/havend &
./bin/router --control-plane http://127.0.0.1:8090 \
  --oidc-issuer https://gitlab.com --oidc-client-id YOUR_CLIENT_ID
./bin/haven login                     # opens your browser
```

Any OpenID Connect provider works the same way.

### Run it on AWS

[infra/aws](infra/aws/README.md) puts Haven on one small EC2 machine with Terraform: HTTPS from Caddy, a hostname from sslip.io (no domain to buy), secrets in Parameter Store, nightly backups to S3, budget alerts, and a GitHub Actions deploy that assumes an AWS role trusted only for `main` (no AWS keys stored anywhere). Then, from a laptop:

```bash
export HAVEN_DOMAIN=<the printed domain>
./bin/haven login                     # keep it running until you click Allow in the browser
./bin/haven deploy --name notes examples/notes
```

The CLI reaches the control plane at `https://api.<domain>`, which accepts only a user's own API token and only the API's user routes.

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
- **A Postgres store with leader election and fencing** ([ADR 0009](docs/adr/0009-postgres-and-leader-election.md)): state is one versioned document written by compare-and-swap; control planes hold a lease judged by Postgres's clock, and every write carries the lease's term, so a former leader that wakes up late cannot overwrite anything. Routers and agents take a list of control planes and move on when one is unreachable. Killing the leader during 200 requests/s: 4,000 of 4,000 succeeded.
- **Autoscaling** ([ADR 0010](docs/adr/0010-autoscaling.md)): routers report request counts; copies follow the rate with a stabilization window so traffic bursts do not flap the count.
- **Canary deploys** ([ADR 0011](docs/adr/0011-canary-deploys.md)): a new release gets 10%, then 50% of requests while its error rate is compared with the serving release's on the same traffic; worse by more than 5 points and it rolls back on its own. A release failing half its requests was rolled back within 6 s, with 34 failed requests out of 30,001.
- **Metrics, SLOs and alerts** ([ADR 0012](docs/adr/0012-metrics-slos-and-alerts.md)): the router measures every request into latency histograms; the control plane keeps six hours per app, judges availability and latency objectives with multi-window burn-rate alerts (Google SRE workbook), and serves Prometheus metrics. Measuring cost no visible throughput.
- **Backups with a tested restore:** a manifest of SHA-256 sums, and a restore drill in the tests and in the AWS runbook.
- **Apps are isolated** ([ADR 0014](docs/adr/0014-app-isolation.md)): each app runs as its own Linux user, in its own process, mount, hostname and IPC namespaces, in a private root where Haven's data does not exist, with no_new_privs, cgroup v2 memory and process limits, and a firewall that lets it answer requests but open no connection. A deliberately malicious app could not read the master key, reach the cloud metadata address, or connect to the control plane.
- **Container images, from the specs** ([ADR 0015](docs/adr/0015-container-images.md)): tags are pinned to digests on deploy; every byte pulled is checked against its SHA-256; layers are unpacked with whiteouts and with paths resolved inside the image, so a symbolic link cannot carry a write onto the host; the image runs as the app's whole read-only filesystem in the sandbox.
- **Deploys survive failover** ([ADR 0016](docs/adr/0016-deploy-queue-and-edge-cache.md)): uploads are kept in Postgres and deploys are jobs claimed with `FOR UPDATE SKIP LOCKED` under a lease, so a deploy a dead leader started is finished by the next one.
- **A cache at the edge:** routers keep answers the app marked fresh, following the shared-cache rules of RFC 9111, and never share one person's private page with another.
- **An MCP gateway against tool poisoning** ([ADR 0017](docs/adr/0017-mcp-gateway.md)): between agents and MCP servers, it pins each tool's definition by hash and hides it if it changes, screens descriptions for instructions aimed at the model, and checks every call against a small policy language (`allow tool read_file when arg path under "/workspace" rate 60/min`).
- **Outgoing connections by allow list** ([ADR 0019](docs/adr/0019-egress-allow-lists-and-scans.md)): `haven egress APP --allow api.openai.com` gives each copy an HTTPS proxy of its own, and the firewall lets the copy reach that proxy and nothing else. The proxy checks names, never lets one resolve to a private or metadata address, and dials the address it checked. Uploads are scanned for credentials and for pinned dependencies with known vulnerabilities, and every parser of untrusted input is fuzzed.
- **Coding agents can use Haven** (`haven mcp`): an MCP server on stdin/stdout, so Claude Code or any MCP client can deploy a folder or an image, read logs and metrics, and share or scale apps (`claude mcp add haven -- haven mcp`). Each tool runs the matching CLI command, so an agent gets the same checks and sign-in as a person, and scripts can call a private app with `Authorization: Bearer $(haven token)`; arguments can never become flags, and deleting needs the app's name repeated. On the live machine, Claude Code built a page from one sentence, deployed it and shared it with a teammate through these tools alone.
- **Kubernetes and high availability** ([ADR 0018](docs/adr/0018-kubernetes-and-ha-aws.md)): a Helm chart where only the leader is Ready, so the Service follows failovers, tested on kind in CI by killing the leader; and a Terraform stack with a VPC, an Auto Scaling group, two load balancers, RDS and ECR.
- **Uploads are untrusted:** archives are unpacked with path checks, no links, and size and file limits; `.env` files are never uploaded; apps get a short allow-list of environment variables.

## Layout

```
web/                    the console: React, TypeScript, Vite; Vitest and Playwright tests
cmd/haven/              CLI for people and coding agents
cmd/havend/             control plane binary
cmd/haven-agent/        node agent binary
cmd/router/             edge router binary
cmd/haven-mcp-gateway/  MCP gateway binary
internal/jobs/          durable job queue with leases (Postgres SKIP LOCKED, or memory)
internal/mcpgw/         MCP gateway: pinning, screening, policy language
internal/controlplane/  API, deploy pipeline, scheduler, node API, route publishing, access and tokens
internal/detect/        works out how to build and start an app
internal/agent/         node agent: runs assigned app copies, heartbeats, ships logs
internal/agentapi/      messages between the control plane and agents
internal/leader/        leader election on a Postgres lease, with fencing terms
internal/endpoints/     lists of control planes; moving on when one is unreachable
internal/metrics/       counters and latency histograms; Prometheus text format
internal/backup/        backups and restores with a checksum manifest
internal/loadtest/      open- and closed-loop load generator (cmd/haven-load)
internal/pgtest/        a fresh Postgres database per test
internal/archive/       packs uploads; unpacks them safely
internal/auth/          signed sessions and codes, shared secrets, OpenID Connect client
internal/authz/         Zanzibar-style permission engine
internal/ratelimit/     token-bucket rate limiter
internal/logstore/      append-only log store (app logs and audit)
internal/vault/         envelope encryption for secrets
internal/runtime/       starts, health-checks and stops app processes
internal/sandbox/       isolation: users, namespaces, private root, cgroups, firewall
internal/oci/           container images: registry client, digest checks, safe unpacking
internal/store/         state: a file saved atomically, or Postgres with fenced writes
internal/router/        routing table, reverse proxy, route watch, login wall, console and API hosts
internal/version/       build version
deploy/             container images, the Helm chart (deploy/helm), and the agent's systemd unit
infra/aws/          Terraform for the live single-machine deployment, and its runbook
infra/aws-ha/       Terraform for a highly available deployment (on demand)
examples/           sample apps, and an MCP gateway policy
docs/               design notes and architecture decision records
```

## Design

The design (architecture, security model, what is built from scratch and why, milestones) is in [docs/design.md](docs/design.md). Decisions are recorded as [ADRs](docs/adr/).

## Development

- `make check` runs formatting and vet; `make test` runs the tests; CI runs both, the race detector against a real Postgres, the console's tests in Chrome, Terraform and shell checks, and an image build on every push. A green build on `main` deploys to AWS.
- Every milestone ends with tests, a short design note, and a recorded demo.
- Releases are signed: each carries Sigstore-signed build provenance and an SPDX SBOM. Check one with `gh attestation verify <sha>.tar.gz --repo Kanchi11/haven` ([ADR 0020](docs/adr/0020-diagnosis-provenance-and-gvisor.md)).
- [CONTRIBUTING.md](CONTRIBUTING.md) explains how to work on Haven; [SECURITY.md](SECURITY.md) explains how to report a vulnerability. Haven is under the [MIT license](LICENSE).
