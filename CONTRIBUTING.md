# Contributing

Thank you for looking. Haven is a learning project kept to a professional standard: every change comes with tests, and every decision that shapes the system comes with a short record of why.

## Set up

You need Go 1.24+, Node 22 and Python 3.

```bash
make test   # Go tests with the race detector
make web    # build the console
make dev    # control plane, one agent and the router, with dev sign-in
make e2e    # end-to-end tests in Chrome
```

Some tests need more than a laptop gives by default:

- `HAVEN_TEST_POSTGRES=postgres://user:pass@host/postgres` runs the Postgres store, leader election and deploy-queue tests against a real database.
- The sandbox tests need Linux and root: `go test -c -o /tmp/sandbox.test ./internal/sandbox && sudo HAVEN_TEST_SANDBOX=1 /tmp/sandbox.test`.
- `go test -fuzz=FuzzExtract ./internal/archive` (and the other `Fuzz` tests) look for inputs that break the parsers of untrusted data.

CI runs all of these, plus Terraform checks, a Kubernetes install on kind with a leader failover, and the console's tests.

## Making a change

1. Open an issue first for anything larger than a fix, so we can agree on the approach.
2. Keep each change focused, with tests that fail without it.
3. If the change is a design decision (a new component, a trade-off, a security boundary), add an ADR in `docs/adr/`: copy the template, keep the headings (Context, Options, Decision, Consequences), and quote measured numbers, not hopes.
4. `gofmt`, `go vet`, `npm run lint` and `npm run typecheck` must pass.
5. Write plainly in docs and messages: short sentences, no jargon a newcomer cannot look up.

Security problems: please follow [SECURITY.md](SECURITY.md), not a public issue.
