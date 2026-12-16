# ADR 0002: Desired state, a reconciler, and processes for M1

- **Status:** accepted
- **Date:** 2026-12-16

## Context

M1 must deploy an app on one machine and keep it running: survive the app crashing, a bad deploy, and the control plane restarting. Later milestones add many machines (M4) and sandboxes (M5), so the M1 design should not need rewriting for them.

## Options

| Option | For | Against |
| --- | --- | --- |
| Imperative: a deploy starts the app and that is all | Simplest | Nothing restarts a crashed app; state after a restart is unknown |
| Desired state plus a reconciler (the Kubernetes controller pattern) | One loop fixes every drift: crash, restart, half-finished deploy; same pattern scales to many machines | A loop to write and test; per-app locking with deploys |
| Run apps in Docker from M1 | Isolation early | Needs Docker on every developer machine; M5 replaces it with gVisor anyway |
| Run apps as processes in their own process group | Works on any Mac or Linux machine with nothing installed; stopping the group stops child processes | No isolation (M5), apps stop when the control plane stops (M4) |

## Decision

- The store records **desired state**: each app's current release. Releases move through `building → starting → live`, or `failed`, or `superseded`.
- A **reconciler** compares desired with actual (running instances) every second: it starts what should run, restarts crashed apps with exponential backoff (1 s doubling to 60 s, reset after a minute healthy, like Kubernetes' CrashLoopBackOff), and on control plane start brings every app back.
- **Deploys** build, start the new instance, wait until it answers HTTP, then make it current and publish the route; the old instance is stopped 2 seconds later. A failed deploy never touches the live release.
- A per-app lock serialises deploys, deletes and reconciliation for that app; the reconciler uses `TryLock` and skips busy apps.
- Apps run as **processes in their own process group** behind an `Instance` interface. When an app's main process exits, the whole group is killed, so nothing is left holding its port.
- State is one **JSON file**, written atomically (temp file, fsync, rename), behind a `Store` interface.

## Consequences

- Zero-downtime redeploys: in the end-to-end test, 200 requests during a redeploy all succeeded.
- Known M1 limits, each assigned to a milestone: no isolation between apps (M5, gVisor); apps stop when havend stops, and a `kill -9` of havend leaves app processes behind (M4, a separate node agent that owns them); state on one machine (M4, Postgres); in-memory app data is lost on redeploy (M3, app databases).
