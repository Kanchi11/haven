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
| M5 | Many machines: control plane, node agents, scheduler, sleep and wake | Kill a worker mid-request; apps move |
| M6 | Isolation and safety | A malicious app cannot reach the metadata endpoint or a neighbour |
| M7 | Cloud, CI/CD and operations: Terraform on AWS, TLS, CI/CD, tracing, load tests | One command builds the platform on AWS |
| M8 | Agent-native: MCP server, repair agent | An agent builds and ships a tool to a teammate |
| M9 | Launch: docs, demo video, open-source release, write-up | |
