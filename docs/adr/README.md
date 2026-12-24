# Architecture decision records

Each significant decision gets a short record: the context, the options considered, the decision and its consequences. Records are never rewritten; a later record supersedes an earlier one.

| # | Decision | Status |
| --- | --- | --- |
| [0001](0001-go-for-the-platform.md) | Go for the platform components | accepted |
| [0002](0002-desired-state-and-reconciliation.md) | Desired state, a reconciler, and processes for M1 | accepted |
| [0003](0003-routes-by-long-poll-watch.md) | The router watches routes with a long poll | accepted |
| [0004](0004-login-at-the-edge-and-zanzibar-permissions.md) | Login at the edge, and Zanzibar-style permissions | accepted |
| [0005](0005-app-services.md) | App services: logs, secrets, data, audit | accepted |
| [0006](0006-web-console.md) | The web console | accepted |
| [0007](0007-many-machines.md) | Many machines: node agents, a scheduler, leases | accepted |
| [0008](0008-scale-to-zero.md) | Scale to zero: idle apps sleep, a request wakes them | accepted |
| [0009](0009-postgres-and-leader-election.md) | State in Postgres, one leading control plane, fenced writes | accepted |
| [0010](0010-autoscaling.md) | Autoscaling on request rate | accepted |
| [0011](0011-canary-deploys.md) | Canary deploys with automatic rollback | accepted |
| [0012](0012-metrics-slos-and-alerts.md) | Request metrics, SLOs and burn-rate alerts | accepted |
| [0013](0013-running-on-aws.md) | Running Haven on AWS | accepted |
| [0014](0014-app-isolation.md) | Isolating untrusted apps | accepted |
| [0015](0015-container-images.md) | Running container images | accepted |
| [0016](0016-deploy-queue-and-edge-cache.md) | A durable deploy queue, and a cache at the edge | accepted |
| [0017](0017-mcp-gateway.md) | An MCP gateway with a policy language | accepted |
| [0018](0018-kubernetes-and-ha-aws.md) | Kubernetes, and a highly available AWS stack | accepted |
| [0019](0019-egress-allow-lists-and-scans.md) | Egress allow lists, pre-deploy scans and fuzzing | accepted |
| [0020](0020-diagnosis-provenance-and-gvisor.md) | Diagnosing failures, signed releases, and gVisor deferred | accepted |

Template: copy `0001`, keep the headings (Context, Options, Decision, Consequences).
