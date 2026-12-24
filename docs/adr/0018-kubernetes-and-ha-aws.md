# ADR 0018: Kubernetes, and a highly available AWS stack

- **Status:** accepted (M7, second part)
- **Date:** 2026-12-23

## Context

Haven runs live on one EC2 machine (ADR 0013), which is cheap and inside the free plan but has no redundancy. Two common ways to run something like Haven with redundancy are on Kubernetes and on plain cloud machines behind load balancers; both should be possible and tested, without paying for them around the clock.

## Decision

**A Helm chart** (`deploy/helm/haven`) and one container image with every program (`deploy/haven.Dockerfile`):

- The control plane is a Deployment of two or more. Only the leader listens (ADR 0009), so only the leader passes the readiness probe, and the Service sends every request to whichever pod leads. Rollouts count only the leader as needed, so they do not wait for standbys that are never Ready by design; for the same reason `helm install --wait` (Helm 4 waits for every replica) cannot finish, and installs wait for the leader instead. Standbys prefer other nodes.
- Routers are a Deployment behind a Service; agents are a DaemonSet, one per node, registering the pod's address so routers on any node reach the apps.
- State, the deploy queue and artifacts live in Postgres, so control-plane pods keep nothing on disk. The chart can run a single Postgres or use a managed one.
- The platform's keys are made once by the chart and kept across upgrades and uninstalls (losing the master key loses every app secret).
- Pods run as a non-root user with no capabilities, a read-only root where possible, and the runtime's default seccomp profile. The agent runs privileged only when sandboxes are turned on (`agent.isolate`), because namespaces, cgroups and nftables need it.
- CI installs the chart on a kind cluster, deploys an app through the leader, checks the router knows it and refuses an unknown name, deletes the leader pod, and checks that a standby takes over with the app still live and can deploy again.

**A highly available AWS stack** (`infra/aws-ha`), to apply, test and destroy: a VPC across two zones without a NAT gateway; an Auto Scaling group whose machines each run a control plane, a router and an agent from one checksummed release; a public load balancer over the routers; an internal one whose health check passes only on the leader, so routers and agents follow it; RDS Postgres; ECR; shared keys and the database URL in Parameter Store; IMDSv2 only; security groups that let each tier reach only the next.

The HA stack also has a CloudWatch dashboard (requests and errors at the load balancer, p95 latency, healthy routers and the leader, the database) and a failover demo (`infra/aws-ha/failover-demo.sh`, step by step in `infra/aws-ha/README.md`): 50 requests a second to an app with two copies while the machine leading the control plane is terminated, counting failed requests. The load generator signs its requests with a Haven token (`haven token`), which routers now accept for apps as Cloud Run accepts identity tokens: checked with the control plane, held to the same sharing rules and rate limits as a browser, and removed before the request reaches the app. For a demo without an OpenID Connect provider the stack can enable dev sign-in, which Terraform allows only when the load balancer is open to a single address.

## Consequences

- Neither is running all the time. The single machine stays the live deployment; the HA stack costs money every hour it runs and is for demonstrations.
- The HA stack serves plain HTTP: TLS at the load balancer needs a certificate for a domain of one's own.
- The chart's Postgres has no replication; for anything that matters, use a managed database.
- `terraform validate` and the kind test run in CI; this machine could not reach Docker Hub or the Terraform registry, so they were not run here.
