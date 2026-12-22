# Haven on AWS: first deployment

One small Arm instance (EC2 `t4g.small`) runs the control plane, one node agent and the router; Caddy in front of it terminates HTTPS. Releases are built by GitHub Actions and installed through SSM. There is no SSH and no stored AWS key anywhere. Everything here is meant to run on the AWS Free plan's credits; the budget emails you as spending passes $25, $50 and $100 (counted before credits).

## What is created

| Piece | Why |
| --- | --- |
| EC2 instance, Ubuntu 24.04 Arm, encrypted 20 GB disk, IMDSv2 only | Runs Haven. Metadata needs a session token, so an app tricked into fetching URLs cannot read the instance's credentials |
| Elastic IP | A fixed address; without a domain, Haven uses `<ip>.sslip.io`, a free wildcard DNS name |
| Security group: 80 and 443 in | Nothing else is reachable; administration is through SSM Session Manager |
| CloudWatch alarm with the `recover` action | If the host fails, AWS moves the instance to healthy hardware |
| S3 bucket for releases | Private, encrypted, versioned; bundles expire after 30 days |
| IAM: instance role, GitHub deploy role via OpenID Connect | Least privilege: the deploy role can upload a release and run one command on this instance, only from `main` |
| Budget with email alerts | Spending visible before the credits run out |
| Nightly backup (systemd timer) to `backups/` in the same bucket | The control plane's whole state, kept 30 days; restored with the drill below |

## Steps

1. Create the AWS account (Free plan) and, in the console, a user or SSO login for yourself with MFA. Install the AWS CLI and Terraform on your Mac (`brew install awscli terraform`) and run `aws configure sso` or `aws configure`.
2. Create the sign-in application. The default is GitLab.com (free, no card): gitlab.com, avatar, **Edit profile**, **Applications**, **Add new application**; name `Haven`; redirect URI `https://example.com/oidc/callback` for now (step 4 replaces it); tick **Confidential** and the scopes **openid** and **email**; save. (Google or another OpenID Connect provider works too: pass `-var oidc_issuer=https://accounts.google.com`.) Store its ID and secret in Parameter Store, so no secret is in Terraform state:
   ```
   aws ssm put-parameter --name /haven/oidc-client-id --type String --value APPLICATION_ID
   aws ssm put-parameter --name /haven/oidc-client-secret --type SecureString --value SECRET
   ```
3. Create everything:
   ```
   cd infra/aws
   terraform init
   terraform apply -var acme_email=you@example.com -var alert_email=you@example.com
   ```
4. Put the printed `oidc_redirect_uri` in the sign-in application's redirect URI (GitLab: Applications, edit `Haven`).
5. In the GitHub repository, Settings, Secrets and variables, Actions, Variables: set `AWS_DEPLOY_ROLE_ARN`, `HAVEN_RELEASES_BUCKET` and `HAVEN_INSTANCE_ID` from the Terraform outputs, and `AWS_REGION`. Then run the `deploy` workflow (Actions tab). Later pushes to `main` deploy after CI passes.
6. Open the printed `console_url` and sign in.
7. Deploy from your Mac: `export HAVEN_DOMAIN=<the printed domain>`, then `haven login` and `haven deploy path/to/app`. The CLI talks to `https://api.<domain>`, which accepts only your own API token and only the API's user routes; the internal routes for routers and node agents are not reachable from the internet.

To remove everything: `terraform destroy` (same variables).

## Restore drill

Do this once after going live, and after any change to how state is stored:

1. Download a backup: `aws s3 cp s3://BUCKET/backups/haven-....tgz backup.tgz`.
2. On your Mac: `./bin/havend restore -in backup.tgz -data /tmp/haven-restored`, then `./bin/havend -data /tmp/haven-restored --dev-login` and a node agent; `haven apps` should list the same apps, and they should serve.

The backup includes `secrets.json`, the master key for app secrets: it is as sensitive as the secrets themselves. The bucket is private and encrypted, and only the instance role can write to `backups/`.

## Notes

- Restarting the node agent stops its apps, which start again shortly; restarting the control plane does not stop them.
- State lives on the instance's disk, backed up nightly; Postgres arrives with M5.4.
- Apps run as the `haven` user without isolation from each other until M6.
