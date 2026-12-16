# Haven

A cloud for small software: a safe home for the tools people build with coding agents. One command gives an app a URL, a login wall and a share button, so a team can use it as easily as a shared document. Every app is treated as untrusted code and runs isolated.

> Status: **M0, foundations.** The edge router routes by hostname and proxies to apps. Deploying (M1) and sharing (M2) come next. See the [milestones](docs/design.md#milestones).

## Try the router

Requires Go 1.24+.

```bash
make test          # unit tests with the race detector
make build         # builds bin/haven and bin/router

# serve any folder as a sample app on port 9001
python3 -m http.server 9001 &

./bin/router --route notes.localhost=http://127.0.0.1:9001
curl -H "Host: notes.localhost" localhost:8080   # proxied to the app
curl localhost:8081/healthz                       # router health
```

Or with Docker: `make up`, then `curl -H "Host: notes.localhost" localhost:8080`.

## Layout

```
cmd/haven/          CLI for people and coding agents
cmd/router/         edge router binary
internal/router/    routing table and reverse proxy
internal/version/   build version
deploy/             container images
docs/               design notes and architecture decision records
```

## Design

The design (architecture, security model, what is built from scratch and why, milestones) is in [docs/design.md](docs/design.md). Decisions are recorded as [ADRs](docs/adr/).

## Development

- `make check` runs formatting and vet; `make test` runs the tests; CI runs both, the race detector and an image build on every push.
- Every milestone ends with tests, a short design note, and a recorded demo.
