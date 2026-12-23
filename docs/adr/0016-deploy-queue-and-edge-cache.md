# ADR 0016: A durable deploy queue, and a cache at the edge

- **Status:** accepted (M5.4, last part)
- **Date:** 2026-12-23

## Context

A deploy ran in a goroutine of the control plane that accepted it. If that control plane stopped (a crash, a lost lease, a planned restart) the deploy was marked failed and the user had to run it again, even though a standby took over within seconds (ADR 0009). And every request went to an app, even for answers the app itself said could be reused for minutes.

## Decision

**Deploys are jobs in a queue** (`internal/jobs`, Postgres table `haven_jobs`):

- The upload is packed and kept as a blob in Postgres, then a `deploy` job is queued. Workers in the leading control plane claim jobs with `SELECT … FOR UPDATE SKIP LOCKED`, so any number of workers share the table without waiting on rows others hold.
- A claim is a **lease** (one minute, renewed every 20 s while the build runs). A control plane that dies stops renewing; once the lease runs out the next leader claims the job and runs the deploy from the kept source. A control plane shutting down on purpose leaves its job unfinished for the same reason.
- Delivery is at least once, so the deploy job is safe to repeat: a release already live completes at once, an interrupted one starts again from its source.
- A job whose worker keeps failing is retried with exponential back-off (2 s, 4 s, … up to 5 minutes) and set aside as dead after its last attempt, kept for a person to look at. A failed build is a finished job, not a retry: it would fail the same way again.
- Without Postgres (one machine, state in a file) the same queue runs in memory.

**Routers keep a shared HTTP cache** (`internal/router/cache.go`), the RFC 9111 rules for shared caches cut down to what is safe without configuration:

- Only answers to GET without `Authorization` or `Range`, that the app marked fresh (`s-maxage`, else `max-age`), not `private`, `no-store` or `no-cache`, that set no cookie and vary at most by `Accept-Encoding`. A client's own `Cache-Control: no-cache` goes past the cache.
- For an app behind the sign-in wall, whose answers may differ per person, the app must also say `public`: otherwise one person's page could be shown to another.
- An entry belongs to one set of serving copies, so a new release starts with an empty cache; nothing is cached while a canary runs, so the canary's error rate stays honest. Least recently used entries leave first; 64 MiB per router by default (`--cache-mb`), 1 MiB per answer, a day at most. `X-Cache: HIT|MISS` and `Age` are set, and `haven_cache_requests_total` counts hits, misses and bypasses.

## Measured

The queue's tests run against both the memory queue and a real Postgres: eight workers draining 40 jobs ran each exactly once; a worker that stopped renewing lost its lease and the job went to another worker, whose completion counted while the first worker's late completion was refused; retries waited their back-off and a job was set aside as dead after its last attempt. `TestDeployResumesOnAnotherMachine` accepts an upload on one control plane that is stopped before building anything; a second control plane with an empty disk, sharing only Postgres, runs the deploy from the kept source and serves the app.

The cache's tests check every refusal rule above, that an answer marked public is shared between two signed-in people while one not marked public is not, that a new release never sees the old one's answers, and that the oldest entries are evicted first.

## Consequences

- Each upload is stored twice for a while (the source blob and the built artifact). Old blobs are not yet collected.
- The cache is per router: two routers each fetch an answer once. A shared cache (Redis or similar) would trade that for a network hop on every hit; at Haven's size the per-router cache is the better trade.
- Jobs could carry more than deploys (webhooks, cleanups): only deploys use the queue so far.
