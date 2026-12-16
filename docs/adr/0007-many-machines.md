# ADR 0007: Many machines: node agents, a scheduler, leases

- **Status:** accepted (supersedes the process-runtime part of ADR 0002)
- **Date:** 2026-12-16

## Context

Until M5 the control plane ran every app itself, on its own machine. M5 makes Haven a cluster: apps run on several machines, survive a machine dying, run as several copies behind the router, and survive the control plane restarting. The demo: kill a machine while requests flow; nothing fails.

## Decisions

### Split the brain from the hands

The **control plane** decides; a **node agent** on each machine runs apps. Every connection is started by the agent (heartbeat, long-poll for assignments, log shipping, artifact download), so machines need no open ports for the control plane and can sit behind NAT. This is the shape of Kubernetes (API server and kubelet) and Nomad (servers and clients).

### Build once, run anywhere: artifacts named by their hash

A release's source is packed once and named by its SHA-256. Agents download it, refuse any bytes whose checksum differs (tested with a tampered artifact), unpack it under the untrusted-archive rules, and build it once per machine; copies of a release on one machine share the build. (Building on the node avoids moving Python virtualenvs between machines, which are not relocatable; M6 replaces this with container images.)

### Placement: spread first, then best fit

For each new copy, among live machines with enough free memory (256 MB reserved per copy for now): prefer the machine with the fewest copies of this app, so one machine failing cannot take every copy down; then the tightest fit (best-fit bin packing keeps large gaps free for big apps); then the name, so placement is deterministic and testable. An app that fits nowhere is reported as unschedulable and placed when a machine appears.

### Liveness: heartbeats and leases

Agents send a heartbeat every second; a machine silent for longer than its lease (5 s) is lost and its copies are placed elsewhere. In the end-to-end test a machine was killed during 400 requests and all 400 succeeded: the router's outlier ejection and safe retries (ADR 0003, M5.1) covered the seconds before the lease ran out.

### Rollouts without downtime

Desired state per app is a serving release, a pending release during a deploy, a number of copies, and a configuration generation (bumped when secrets change). A new release or generation starts next to the old copies; the old copies are retired only once the new set is fully ready. A release whose copy fails to start fails the deploy, and the old copies keep serving.

### Restarts of either side

- **The control plane restarts:** agents keep every app running. The new control plane waits a grace period (3 s) to hear heartbeats, adopts the copies that are still wanted, and only then places or stops anything, so restarting the brain restarts no app. Assignments are not served before that grace period ends, because an empty answer would tell every agent to stop everything.
- **An agent crashes:** each app's process group is recorded in a run file; a restarted agent stops whatever a previous agent left running before starting its own, so nothing runs twice or holds a port forever. (Tested by killing an agent with `kill -9`.)
- **A node's log shipping** is bounded: if the control plane is unreachable for long, the oldest lines are dropped and counted rather than exhausting the machine's memory.

### Security between the parts

Agents use a node token that opens only the node endpoints; user and router tokens cannot read assignments (they carry secrets), and the node token cannot use the user or router APIs. A node can write logs only for apps placed on it.

## Consequences

- Known limits, each with a milestone: app data lives on the machine that runs the copy and does not follow it when it moves (M5.4, Postgres per app); the control plane is still one process with its state in a file (M5.4, Postgres and leader election); apps listen on 127.0.0.1, which suits several agents on one machine, while separate machines need the agent to front its apps (M7); memory reservations are not enforced until cgroups (M6).
