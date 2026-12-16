# ADR 0005: App services: logs, secrets, data, audit

- **Status:** accepted
- **Date:** 2026-12-16

## Context

M3 gives every app what it needs without setup: output it can search, secrets that never sit in plain text, storage that survives redeploys, and a record of who changed what. Apps are untrusted, so each service must also protect the operator from the app.

## Decisions

### Logs: a log store built from scratch

| Option | For | Against |
| --- | --- | --- |
| One file per release (M1) | Simple | No search, no time queries, unbounded growth, lost on prune |
| Loki or Elasticsearch | Industry tools | Another service to run; hides the interesting part |
| **Segmented append-only log** (Kafka's design, a database's write-ahead log) | Small, fast, every property testable | Single machine until M5 |

Records are `[length][CRC-32C][payload]` in segment files named by their first sequence number. On open, the newest segment is scanned and a torn tail (a crash mid-write) is cut back to the last whole record; a bad checksum in an older segment is reported as corruption, not silently dropped. A sparse index (one point per 4 KB) makes "from record N" and "since 10 minutes ago" binary searches: reading the last minute of a 200,000-line log takes 40 µs (535 µs before a bug in the search predicate was found by the benchmark). Appends cost about 340 ns, buffered; segments are fsynced when sealed and the audit log on every write. Segments are deleted oldest-first past 64 MB per app. Followers (`haven logs -f`, the dashboard) wait on a channel closed at every append and receive server-sent events, which browsers resume after a dropped connection.

Apps' output passes through a line writer that redacts secret values (longest first, and never split across the pieces of an over-long line). The CLI strips terminal escape sequences before printing, since a hostile app could otherwise recolour, hide or rewrite what the operator sees.

### Secrets: envelope encryption

Each app has a random 256-bit data key; a master key wraps the data keys; values and keys are sealed with AES-256-GCM. The additional authenticated data binds each ciphertext to its app and name, so a value copied to another app or secret fails to open. Rotating the master key re-wraps one small key per app. Values are write-only through the API, never logged, never audited (only names are), and injected as environment variables; setting a secret restarts the app with zero downtime. Names that would let an app or user subvert the runtime (`PATH`, `LD_PRELOAD`, `PORT`, `HAVEN_*`) are refused.

### Data: a persistent folder and SQLite

Each app gets `HAVEN_DATA_DIR` (mode 0700), kept across redeploys and deleted with the app, and `HAVEN_SQLITE_PATH` inside it. SQLite needs no server, which keeps Haven at $0 and single-binary on one machine. Postgres per app arrives with M5, when apps can move between machines and a local file no longer follows them.

### Audit

Deploys, ownership, sharing, secrets (names only) and deletions are recorded per app and in a platform-wide log, in the same log store. Deleting an app deletes its trail, so the next owner of the name cannot read it; the platform log keeps the deletion.

## Consequences

- Known limits: disk quotas are not enforced until cgroups in M6; logs and data live on one machine until M5; the master key sits in the data folder next to the state (a cloud KMS holds it in M7).
