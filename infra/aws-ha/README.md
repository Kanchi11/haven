# Haven on AWS, highly available (on-demand demo)

The everyday deployment is `infra/aws`: one small machine, inside the free
plan. This stack is the version that survives losing a machine, built to
apply, test and destroy, because it costs money every hour it runs (two
load balancers, a database and two or more machines: roughly $2 a day in
us-east-2 at the time of writing; check the AWS pricing pages, and note it
draws down free-plan credits).

```
            internet
               │ :80
        ┌──────▼──────┐  public ALB (router target group, health :8081)
        └──┬───────┬──┘
   ┌───────▼─┐   ┌─▼───────┐   Auto Scaling group across two zones;
   │ router  │   │ router  │   every machine runs all three programs
   │ agent   │   │ agent   │
   │ havend* │   │ havend  │   * the leader: only it listens on :8090
   └───┬─────┘   └────┬────┘
       │ internal ALB :8090 (healthy = the leader) ◄─ routers, agents
       └──────┬───────┘
         ┌────▼────┐
         │   RDS   │  Postgres: state, deploy queue, artifacts, the lease
         └─────────┘
```

* **VPC** with public subnets (machines, public ALB) and private subnets
  (database) in two zones; no NAT gateway. Security groups let each tier
  reach only the next one.
* **Auto Scaling group** from a launch template (IMDSv2 only, encrypted
  disks). Each machine installs the release named by `release_sha`
  (checksum verified), reads the shared keys and the database URL from
  Parameter Store, and starts havend, the router and the agent.
* **Failover**: control planes campaign for a lease in Postgres; the
  internal ALB's health check passes only on the leader, so routers and
  agents follow it. Deploys in progress resume on the new leader (the
  deploy queue). Losing a machine: the group replaces it.
* **RDS Postgres** (single zone, to keep the cost down; `multi_az = true`
  adds database failover).
* **ECR** repository for the container image.

Plain HTTP only: TLS at an ALB needs an ACM certificate for your domain.

## Use

```sh
cd infra/aws-ha
terraform init
terraform apply -var release_bucket=haven-releases-<account> -var release_sha=<sha> -var domain=<your domain>
# point *.<domain> at the url output, test, then:
terraform destroy
```
