# ADR 0003: The router watches routes with a long poll

- **Status:** accepted
- **Date:** 2026-12-16

## Context

The router needs the control plane's routing table, quickly after every change (a deploy, a crash), and must keep working if the control plane is down or restarts.

## Options

| Option | For | Against |
| --- | --- | --- |
| Control plane pushes to a router admin API | Immediate | A restarted router has no routes until the next change; the control plane must track every router |
| Router polls every few seconds | Simple, stateless | Seconds of stale routes; constant load |
| Long poll (the router asks "anything newer than version N?" and the server holds the request until there is) | Changes arrive in milliseconds; one open request per router; a restarted router asks from zero | Versions must survive control plane restarts |
| gRPC streaming (Envoy's xDS) | Industry standard at scale | A dependency and protocol that M1 does not need |

## Decision

Long poll on `GET /v1/routes?epoch=E&after=N`, held up to 25 seconds. The table carries a version and an **epoch**, a random ID chosen when the control plane starts. Versions restart at zero after a restart, so a router whose epoch differs gets the table at once instead of waiting for a higher version. The router swaps in each new table atomically.

If the control plane cannot be reached, the router **fails static**: it keeps serving the last table and retries with backoff (1 s doubling to 10 s).

## Consequences

- A route changes within milliseconds of a deploy or a crash.
- Etcd watches and Consul blocking queries work the same way; moving to xDS later only replaces the watch loop.
