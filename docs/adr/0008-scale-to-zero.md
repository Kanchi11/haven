# ADR 0008: Scale to zero: idle apps sleep, a request wakes them

- **Status:** accepted
- **Date:** 2026-12-16

## Context

Most apps an agent builds for a team are used a few times a day. Keeping a copy of each running all day costs memory that busy apps need, which is the main cost of hosting small software. Scale to zero frees that memory while keeping the app one click away, as Cloud Run, Knative and Fly Machines do. The cost is a cold start: the first request after a quiet period waits while a copy starts.

## Decisions

### Only the router knows about traffic, so it reports it

The router records the hosts that had requests and reports them to the control plane every 5 seconds in one call (`POST /v1/activity`), instead of a call per request. The control plane keeps the time of each app's last request in memory.

### Sleep is desired state

An app quiet for longer than its sleep period (15 minutes by default; per app `haven sleep APP --after 30m` or `--never`) is marked `asleep` in the store. The scheduler then wants zero copies of it, and the copies are stopped the same way as for any other change of desired state. Nothing else needs to know how sleeping works. Apps with a deploy in progress never sleep.

After a control plane restart, the quiet clock starts at the restart: silence the control plane did not observe never puts apps to sleep, so a restart cannot put the whole cluster to sleep at once (tested).

### A sleeping app keeps its address

The routes the router watches list sleeping hosts separately. A request to one is **held**, not answered with 404 or 503:

1. The login wall runs first. Strangers and people without access are turned away before anything wakes, so they cannot run up the cost of an app (tested).
2. The router asks the control plane to wake the app (`POST /v1/wake`), **once per app** however many requests arrive together. In the test, 20 simultaneous requests caused one wake call.
3. The held requests wait for the route watch to show a ready copy, then go through. A wake that takes longer than 30 seconds is answered with 503 and `Retry-After`.

The control plane records each cold start's duration (`cold_start_ms` in its log, `app.ready` in the app's audit log), to measure later against a target.

### Changes while asleep

- A deploy wakes the app: the new release must start and pass its health check before it can replace the old one.
- Changing secrets while asleep does not wait for copies; the new configuration is used when the app wakes (tested).
- Only people who may deploy an app may put it to sleep or wake it by hand; the activity and wake calls accept only the router's internal token.

## Consequences

- The first request after a quiet period waits for a start. First measurement, with the real programs on one machine: 960 ms for a static site and 939 ms for a Flask app whose build the machine already had. Almost all of it was Haven's own timers: an agent reported a copy as ready only at its next once-a-second heartbeat, and readiness was polled every 200 ms. Now an agent reports every change in a copy's state at once, and polls readiness every 25 ms for the first 2 seconds. Measured again (three wakes each): a static site, served by the agent itself, answers 1–4 ms after waking; the Flask app 159–205 ms, close to Python's own start-up time. A machine that has never run the release must build it first, which takes longer for a Python app; M6's container images remove most of that wait.
- Apps with background work (cron jobs, queues) should run with `--never`; Haven cannot see work that does not come through the router.
- An app's in-memory state is lost when it sleeps. Apps that keep data must use storage, which arrives with M5.4.
