# ADR 0009: State in Postgres, one leading control plane, fenced writes

- **Status:** accepted (first part of M5.4)
- **Date:** 2026-12-21

## Context

Until now the control plane kept its state in one file on one machine. If that machine stopped, nobody could deploy, share or change anything (apps kept running: see ADR 0007). Running two control planes at once on one file would be worse: both would schedule, and the last writer would silently erase the other's changes ("split brain").

## Decisions

### The state moves to Postgres, as one versioned document

`store.Postgres` keeps the same `State` the file held, in one `jsonb` row with a version number. Reads come from memory; each change writes the whole new state in one statement. Normalised tables would allow queries the platform does not need yet and would mean rewriting every caller; the document keeps the change small and the interface (`View` / `Update`) unchanged. Schema changes are numbered migrations embedded in the binary, applied in order under an advisory lock, so control planes starting together apply each one once (tested with four at once).

### One leader, chosen by a lease in the same database

`leader.Elector` keeps a row: role, holder, term, expiry. A candidate takes it when it is free or expired, which increases the term; the leader renews every third of the lease (lease 5 s). All comparisons use Postgres's `now()`, so machines whose clocks disagree cannot disagree about who leads. A leader that cannot renew in time, judged on its own clock from when each renewal was sent, stops by itself. A planned shutdown resigns, so a standby takes over at once instead of after the lease.

A standby does not listen at all until it leads. Routers and node agents take a list of control-plane addresses and move to the next one when a request cannot even connect; a request that reached a server and failed is never retried elsewhere, since it may have taken effect (`internal/endpoints`).

### Every write is fenced

A lease alone is not enough: a leader can be paused (a long garbage collection, a frozen virtual machine) past its lease, wake up still believing it leads, and write. So each write succeeds only if, in the same statement, the version is the one the writer read and the writer still holds the current term with an unexpired lease. A former leader's write is refused with `ErrNotLeader` (tested: `TestFencedWritesStopAFormerLeader`), and a write from a stale copy with `ErrConflict`, after which the copy is reloaded.

### A new leader holds routes until machines report in

Found by the failover test below: a control plane that has just taken over does not yet know which copies are running, and the first routes it served were empty, so the router answered 82 requests with "no such app". Routes are now held until the sync grace (3 s, the same wait that already held scheduling) has passed and agents have reported their running copies.

## Measured

Two control planes on one Postgres, one node agent and one router, both listing both control planes; an app taking 200 requests a second through the router for 20 s; the leading control plane killed with `kill -9` at 5 s.

| | Result |
| --- | --- |
| App requests | 4,000 of 4,000 answered 200; p99 3.75 ms, max 9.5 ms |
| Standby takes over | after the 5 s lease expired, as term 2 |
| Router while no control plane answered | kept its routes; 3 log lines (before the fix: 99,043 in 5 s, spinning between the two) |
| A third control plane started afterwards | waited for the lease, led as term 3, loaded the same state (the app, state version 8) |

The data plane never depended on the control plane being up: the router keeps its routes and the agents keep their copies running, so a takeover costs control-plane availability (about 5 s), not app availability.

## Limits, next

- Two control planes on *different* machines also need the files that are still local: build artifacts, `secrets.json` (the master key and signing keys) and the logs. Next: artifacts in Postgres or S3, the master key from a key-management service (AWS KMS on AWS), logs shipped to shared storage.
- The command-line tool takes one address; with several control planes it should take a list as routers and agents do.
- Dependencies: this adds the first outside Go module, `github.com/jackc/pgx/v5` v5.7.2, verified against Go's checksum database when it was added.
