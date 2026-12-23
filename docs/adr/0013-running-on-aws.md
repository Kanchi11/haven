# ADR 0013: Running Haven on AWS

- **Status:** accepted (M7, first part; live since 2026-12-22)
- **Date:** 2026-12-23

## Context

Haven had to run somewhere real: on the internet, over HTTPS, deployed automatically from GitHub, for $0 over the six months it is needed. The AWS Free plan gives up to $200 of credits over six months and cannot charge a card beyond them, which fits. Going live also showed that several things assumed in advance were not true of a new account in December 2026.

## Options

1. **The full M7 design at once:** a VPC with private subnets, an Auto Scaling Group behind a load balancer, RDS. Right for scale, but the load balancer and database alone would spend the credits in a few months, and none of it is needed to serve a few apps.
2. **One small machine, everything else as code:** one EC2 instance running all of Haven, with Terraform for every piece so the larger design can replace it piece by piece.

## Decision

Option 2: one t4g.small (2 Arm cores, 2 GB) in the account's region, about $15 to $18 a month.

- **Names and HTTPS without a domain:** sslip.io turns `16-58-235-58.sslip.io` into the machine's address, and Caddy gets a Let's Encrypt certificate for each name on first use. Caddy asks the router's `/tls-allow` before each certificate, so only Haven's own names and existing apps get one (nobody can make it request certificates for arbitrary names).
- **No AWS keys stored anywhere:** GitHub Actions deploys by assuming an IAM role through OpenID Connect, trusted only for `main` of this repository. People use `aws login`, which hands out short-lived credentials.
- **Secrets** (the sign-in client's secret) are in SSM Parameter Store, read by the machine's own role at boot; none is in Terraform state or the repository.
- **Deploys:** CI builds and tests; on success, the deploy workflow uploads a release to S3 and asks the machine through SSM to install it, check its health and roll back if the check fails.
- **The CLI's address:** the control plane listens only inside the machine. The router serves `api.<domain>`, which passes only the API's user routes, only with a user's own token, refuses the internal token from outside, and is rate limited.
- **Recovery:** a CloudWatch alarm recovers the instance if AWS's hardware check fails; state is backed up to S3 every night, and the restore is a drill in the runbook.

## What going live taught

- **AWS's new account experience** allows **one region** per account, its home region (here us-east-2), and denies every other region through a service control policy that no permission can override. It also has no IAM Identity Center and no console passwords for IAM users. Region is therefore a required setting, found by asking which region answers, not assumed.
- **GitHub's OIDC subject** now names a repository with its permanent ids, `repo:Kanchi11@30665819/haven@1499496205:ref:refs/heads/main`, as well as by name. The role's trust accepts both; the id form is the safer one, since a repository later created under a reused name gets new ids.
- **Sign-in provider:** Google Cloud asked for a card to create an OAuth client, so sign-in uses GitLab.com. Nothing in Haven was specific to Google; the issuer became one Terraform setting.
- **Terraform and `aws login`:** the Terraform AWS provider does not yet read `aws login` sessions; `aws configure export-credentials` hands it short-lived keys for one shell instead.
- **macOS certificate checks** once rejected a two-hour-old Let's Encrypt certificate as "not standards compliant" and accepted it minutes later; Apple's check looks things up online. Retrying is the remedy, not changing the certificate.

## Consequences

- One machine is a single point of failure: a hardware fault means minutes of downtime while the alarm recovers it, and a lost disk means restoring last night's backup. The rest of M7 (several machines behind a load balancer, RDS) removes both, run only for demos to stay within the credits.
- An account on the new experience cannot spread Haven across regions without upgrading, which cannot be undone and ends the Free plan's spending cap.
- Everything is in Terraform, so `terraform destroy` removes it all, and the same files rebuild it in a new account.
