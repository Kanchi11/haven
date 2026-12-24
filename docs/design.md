# Haven design

The full design document, with the architecture diagram, lives in the project's design doc (shared separately). This file keeps the parts the code depends on, so the repository stands on its own.

## Problem

Coding agents let anyone build a small tool in an afternoon. Running it for colleagues still needs hosting, a database, login, permissions and someone to keep it alive, so these tools end up on one laptop or exposed on the open internet. Haven gives them a safe home: deploy with one command, private by default, shared like a document.

## Architecture

A control plane decides what should run; workers run it. Every request to an app passes the edge router's login and permission check first.

- **Request path:** browser → edge router (TLS, host lookup) → permission engine → app sandbox on a worker. Sleeping apps are woken by the scheduler while the router holds the request.
- **Deploy path:** CLI or agent → control plane API → desired state in Postgres → build service (image and pre-deploy scans) → scheduler → node agent starts the sandbox → router moves traffic to the new version.
- Components only move reality toward the desired state stored in Postgres, so any of them can crash, restart and converge again.

## Built from scratch

Edge router, control plane, scheduler, node agent, permission engine and a small log store are written here; Postgres, BuildKit/containerd, gVisor, OpenID Connect, Next.js, OpenTelemetry and Terraform are used as they are.

## Security model

Every app is treated as hostile: gVisor sandbox per app, cgroup limits, default-deny egress (the cloud metadata endpoint and private ranges blocked), authentication and authorization at the router before any request reaches an app, a signed identity token instead of plain headers, encrypted per-app secrets, pre-deploy scans (dependencies, secrets, MCP tool descriptions), and an audit log.

## Milestones

| | Milestone | Demo |
| --- | --- | --- |
| M0 ✓ | Foundations: repo, CI, local dev, router core | Router proxies by hostname |
| M1 ✓ | Deploy one app on one machine | `haven deploy .` serves a Flask app |
| M2 ✓ | Login and sharing | Sam can open the app, a stranger cannot |
| M3 ✓ | App services: database, storage, secrets, logs | A to-do app that knows who added what |
| M4 ✓ | Web console: apps, live logs, sharing, secrets, audit | Share an app from the browser |
| M5 | Many machines and scaling. 5.1 ✓ load balancing, safe retries, rate limits; 5.2 ✓ node agents, scheduler, leases, rollouts; 5.3 ✓ scale to zero; 5.4 ✓ Postgres store, leader election, backups with a tested restore, a durable deploy queue and an edge cache ([ADR 0016](adr/0016-deploy-queue-and-edge-cache.md)); 5.6 ✓ autoscaling, canary deploys with automatic rollback. 5.5 ✓ request metrics, SLOs with burn-rate alerts, trace ids, dashboards, Prometheus endpoints. Live on AWS since 22 December 2026 ([ADR 0013](adr/0013-running-on-aws.md)) | Kill a worker mid-request; apps move (400 of 400 requests succeeded) |
| M6 | Isolation and safety. First part ✓: each app as its own user in namespaces and a private root, cgroup v2 limits, no outgoing connections by default ([ADR 0014](adr/0014-app-isolation.md)). Container images ✓: pulled and verified from OCI registries, unpacked safely, run isolated ([ADR 0015](adr/0015-container-images.md)). A network namespace per copy ✓. Egress allow lists, pre-deploy scans and fuzzing ✓ ([ADR 0019](adr/0019-egress-allow-lists-and-scans.md)). gVisor deferred, with the reasons and what would bring it back ([ADR 0020](adr/0020-diagnosis-provenance-and-gvisor.md)) | A malicious app cannot reach the metadata endpoint or a neighbour |
| M7 | Cloud, CI/CD and operations on AWS, all in Terraform. First part ✓: one live machine, HTTPS, backups to S3, budget alerts, keyless deploys from GitHub Actions ([ADR 0013](adr/0013-running-on-aws.md)). Second part ✓: a Helm chart tested on kind with a leader failover, and an on-demand HA stack: VPC, Auto Scaling behind load balancers, RDS, ECR ([ADR 0018](adr/0018-kubernetes-and-ha-aws.md)). A CloudWatch dashboard and a scripted failover demo ✓. Its first run on AWS found a real bug (copies listened on loopback only, so routers on other machines got 502), since fixed; the run is to be repeated. Signed build provenance and an SBOM for every release ✓ ([ADR 0020](adr/0020-diagnosis-provenance-and-gvisor.md)) | A merge rolls out to AWS with no downtime; an instance terminated under load drops no requests |
| M8 | Agent-native and agent safety. First part ✓: an MCP gateway with pinned tool definitions, poisoning checks, per-call rules in a policy language, rates and audit ([ADR 0017](adr/0017-mcp-gateway.md)). A Haven MCP server ✓ (`haven mcp`: deploy, logs, metrics, sharing and scaling as tools, tested with the official MCP SDK). Demo done 23 December: Claude Code, given one sentence, wrote a page, deployed it to the live Haven with `deploy` and shared it with a teammate with `share`; no one ran a command or opened the dashboard. Tool results screened ✓; description screening measured on MCPTox (44% blind, 72% after one fix, 0.3% false alarms). Diagnosis of failed deploys ✓ (`haven why`, the console, and a `diagnose` tool for agents, [ADR 0020](adr/0020-diagnosis-provenance-and-gvisor.md)). Next: comparing text screening with the activation probes from the agent-hijack research | A poisoned MCP server is flagged and its hijack blocked |
| M9 | Launch. License, security and contributing guides ✓; write-up and demo video script drafted. Next: record the video, publish the write-up, announce | |
