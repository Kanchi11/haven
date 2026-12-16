# ADR 0001: Go for the platform components

- **Status:** accepted
- **Date:** 2026-12-15

## Context

Haven's core (edge router, control plane, scheduler, node agent, CLI) handles many concurrent connections, talks to Linux and container runtimes, and ships to machines we do not control. It is also a learning and portfolio project, so the language should be one used widely for this kind of software.

## Options

| Option | For | Against |
| --- | --- | --- |
| Go | Standard for cloud infrastructure (Kubernetes, Docker, containerd, Terraform); goroutines make concurrent servers simple; single static binary; fast builds | Less control over memory than Rust; garbage collector pauses (small for this workload) |
| Rust | Memory safety without a garbage collector; top performance | Slower to write and to learn; smaller ecosystem for container orchestration |
| Python | Same language as the research code | Weak fit for long-running concurrent servers and static binaries |

## Decision

Go for all platform components. TypeScript (Next.js) for the dashboard; Python only for scanners that reuse the agent-hijack research code.

## Consequences

- Standard library first (`net/http`, `httputil`, `log/slog`); add dependencies only with a reason recorded here.
- Every package is tested with the race detector in CI.
