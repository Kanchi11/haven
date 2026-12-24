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

Gotchas from the first run: the first Auto Scaling group in an account can fail with "Access denied … AWSServiceRoleForAutoScaling" while AWS creates that role (apply again a minute later); and `aws login` credentials last only a little while, so sign in again (unset the old `AWS_*` variables first) just before step 5.

## Run the failover demo

About an hour at the terminal, a few dollars of free-plan credits, and
everything is destroyed at the end. Run from the repository root on your
Mac, with your AWS credentials loaded as for `infra/aws`:

```sh
eval "$(aws configure export-credentials --profile haven --format env)"
```

**1. Build the tools and pick the release** (any commit on `main` whose
Deploy run went green has its release in the bucket):

```sh
make build
go build -o bin/haven-load ./cmd/haven-load
SHA=$(git rev-parse origin/main)
ME="$(curl -s https://checkip.amazonaws.com)/32"
```

**2. Create the stack** with a placeholder domain; the load balancer's
address is needed for the real one.

```sh
terraform -chdir=infra/aws-ha init
terraform -chdir=infra/aws-ha apply -var release_bucket=haven-releases-645299810603 \
  -var release_sha=$SHA -var allowed_cidr=$ME -var dev_login=true -var domain=pending.invalid
```

**3. Give it a domain.** sslip.io turns an address into a name, so take one
of the load balancer's addresses and apply again; the group replaces its
machines with ones that know the domain (about 10 minutes).

```sh
IP=$(dig +short $(terraform -chdir=infra/aws-ha output -raw url) | head -1)
DOMAIN="$(echo $IP | tr . -).sslip.io"
terraform -chdir=infra/aws-ha apply -var release_bucket=haven-releases-645299810603 \
  -var release_sha=$SHA -var allowed_cidr=$ME -var dev_login=true -var domain=$DOMAIN
```

**4. Sign in and deploy two copies of an app** (dev sign-in: any email;
only your address can reach the load balancer):

```sh
export HAVEN_SERVER=http://api.$DOMAIN HAVEN_LOGIN_URL=http://login.$DOMAIN
./bin/haven login
./bin/haven deploy examples/notes --name notes
./bin/haven scale notes 2
./bin/haven nodes
```

`haven nodes` should list two machines, one copy each.

**5. Run the demo.** Open the dashboard (`terraform -chdir=infra/aws-ha
output dashboard`) in a browser, then:

```sh
DOMAIN=$DOMAIN infra/aws-ha/failover-demo.sh
```

It sends 30 requests a second (under the default limit of 50 per person and app) for three minutes, terminates the machine
leading the control plane after 40 seconds, and prints how many requests
failed. The Auto Scaling group starts a replacement on its own.

**6. Destroy everything**, and check it is gone:

```sh
terraform -chdir=infra/aws-ha destroy -var release_bucket=haven-releases-645299810603 \
  -var release_sha=$SHA -var allowed_cidr=$ME -var dev_login=true -var domain=$DOMAIN
```

The load balancer's address can change while the stack runs (rarely, in an
afternoon). If the names stop answering, repeat step 3.
