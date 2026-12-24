# Session handoff — Haven

Everything needed to continue Haven with any assistant or on your own. Last updated **2026-12-23**, when M9's launch files were finished.

Read in this order: this file (setup, status, rules), [design.md](design.md) (architecture and milestones), the [ADRs](adr/README.md) (every decision with its reasons and measurements), then the [README](../README.md) (commands).

---

## 1. How to resume with a new Claude (paste this)

> I'm continuing Haven (github.com/Kanchi11/haven), a small platform I built from scratch in Go for hosting the apps that coding agents write. One command gives an app a private HTTPS address, sign-in and a share button, and every app runs sandboxed. It is live on AWS. I'm a working full-stack engineer; this is a portfolio project, and its MCP gateway connects to my research project agent-hijack (github.com/Kanchi11/agent-hijack).
>
> Please read docs/HANDOFF.md (status in section 4, next steps in section 5, rules in section 6), then docs/design.md and the ADR index. Confirm the next step, then continue.
>
> How I work: $0 budget (AWS Free plan only); real work, no mock-ups or fake data; explain what you do; keep the docs and our chat updated as we go.

---

## 2. What Haven is

A control plane decides what runs. Node agents run each app copy in a sandbox: its own Linux user and namespaces, a read-only root, cgroup v2 limits, and no outgoing connections unless allowed. A router in front checks sign-in and sharing (Zanzibar-style tuples) before any request reaches an app.

State lives in Postgres, with leader election and fenced writes. Deploys go through a Postgres job queue. Apps are folders (static, Python, Node, Procfile) or OCI images. The web console is React + TypeScript. Coding agents use Haven through `haven mcp`, and `haven-mcp-gateway` protects agents from poisoned MCP tools.

| Where | What |
| --- | --- |
| `cmd/haven` | The CLI, including `haven mcp` (an MCP stdio server) and `haven why` |
| `cmd/havend` · `cmd/haven-agent` · `cmd/router` | Control plane, node agent, router |
| `cmd/haven-mcp-gateway` · `internal/mcpgw` | MCP gateway: pinning, description and result screening, policy language |
| `internal/sandbox` · `internal/oci` · `internal/egress` | Isolation, container images, the per-copy egress proxy |
| `internal/diagnose` | Rules behind `haven why` |
| `internal/store` · `internal/leader` · `internal/jobs` | Postgres store, leader lease, deploy queue |
| `web/` | Console (Vite, vitest, Playwright e2e) |
| `deploy/helm` · `infra/aws` · `infra/aws-ha` | Helm chart; the live single-machine AWS stack; the on-demand HA stack |
| `docs/adr/` | 20 decision records, each with measurements |

## 3. Running it

- **Build and test:** `make build`, `make test`, `make web-test`. Go 1.24.
- **Full Go suite including the sandbox and Postgres tests** (Linux, root):
  `HAVEN_TEST_SANDBOX=1 HAVEN_TEST_POSTGRES="postgres://…" go test ./...`
  The MCPTox measurement test needs `HAVEN_MCPTOX` pointing at a local copy of the data. The data never goes into the repo.
- **`vendor/` is not in the repo** (git-ignored). The Docker image downloads modules with `-mod=readonly`, with checksum verification on.
- **Live server:** https://16-58-235-58.sslip.io (one `t4g.small` in us-east-2). Pushing to `main` builds a signed release (SBOM and provenance attestations), uploads it to S3, and installs it through SSM. There is no SSH and no stored AWS key; GitHub authenticates with OIDC.
- **CLI against the live server:** `export HAVEN_DOMAIN=16-58-235-58.sslip.io`, then `haven login`. Apps currently live: `web`, `web2` and `learned` (the M8 demo, made by Claude Code).
- **AWS sign-in on the Mac:**
  ```
  aws login --profile haven
  eval "$(aws configure export-credentials --profile haven --format env)"
  ```
  Your AWS browser isn't the default one, so copy the link `aws login` prints. Credentials expire quickly. When they do, run `unset AWS_ACCESS_KEY_ID AWS_SECRET_ACCESS_KEY AWS_SESSION_TOKEN AWS_CREDENTIAL_EXPIRATION` and sign in again. Terraform is at `~/.local/bin/terraform`.
- **HA stack (`infra/aws-ha`):** create it only for a demo and destroy it the same day. It has RDS and two load balancers. Steps are in its README. Destroy it with:
  ```
  ~/.local/bin/terraform destroy -var "allowed_cidr=203.0.113.7/32" -var "domain=example.com" -var "release_bucket=unused" -var "release_sha=$(git rev-parse HEAD)"
  ```
  Then confirm that `terraform state list` prints nothing. Check this before assuming the stack is gone: the last destroy was started late on 2026-12-23.

## 4. Status (2026-12-23)

| Milestone | State |
| --- | --- |
| M0–M5 | Done: deploys, sign-in and sharing, app services, console, many machines, scale to zero, Postgres HA, autoscaling, canaries, metrics and SLOs |
| M6 isolation | Done: users and namespaces, OCI images, network namespace per copy, egress allow lists, pre-deploy scans, fuzzing. gVisor deferred (ADR 0020) |
| M7 cloud and operations | Done: live single machine, keyless deploys, backups, Helm chart with a failover test, HA stack, dashboard, failover demo, signed releases. **The failover demo needs one repeat run** (below) |
| M8 agents | Done: `haven mcp`, the gateway, result screening, the MCPTox measurement (44.4% blind, 72.1% after one fix, 0.3% false alarms), the Claude Code demo, `haven why` |
| M9 launch | License (MIT), `SECURITY.md`, `CONTRIBUTING.md` done. Write-up and video script drafted. Not yet: recording, publishing, announcing |

**The one open bug story:** the first AWS failover run (ADR 0018) found that app copies listened on loopback only. Routers on other machines got 502 (8,067 of 9,001 requests), even though failover itself took 15 s. This is fixed: agents now forward from the machine's address, and a test uses a real interface address. The demo rate was also lowered to 30 requests/s, because 50/s hit the per-user rate limit (845 × 429). The fixed version hasn't been run on AWS yet.

## 5. Next steps

1. **Repeat the AWS failover demo** with the fix: `infra/aws-ha/README.md` steps 1–6, then `failover-demo.sh`. Record the success rate in ADR 0018, then destroy the stack.
2. **Record the demo video** from the script in the "Building Haven" doc (link below), then publish the write-up and announce.
3. **Turn on GitHub private vulnerability reporting** (repo Settings → Code security). `SECURITY.md` points to it.
4. **Research link:** compare the gateway's text screening with activation probes from agent-hijack on the same MCPTox tools.
5. **Later:** gVisor for apps from outside one organisation (ADR 0020 lists what would bring it back).

## 6. Working rules (keep these)

- **$0, AWS Free plan only, region us-east-2.** Never click "upgrade" or activate advanced features: it can't be undone and it ends the spending cap.
- **Secrets never go in chat:** GitHub tokens, AWS keys and OIDC secrets go only in your Terminal, GitHub secrets or SSM. Terraform state and `*.tfvars` are git-ignored.
- **Dev login** is only for a machine nobody else uses. The HA stack allows it only with an `allowed_cidr` of a single /32 (a Terraform precondition enforces this).
- **MCPTox:** publish only aggregate numbers; the dataset stays out of the repo.
- **Workflow files:** an assistant without write access to `.github/workflows` writes `setup/<name>.yml.txt`, and you `mv` it into place before committing.
- **No checksum bypasses** (`GOSUMDB=off` and the like).
- **Every claim needs a test or a measured run,** recorded in an ADR with its numbers, including the ones that went badly.
- Commits as `Kanchi11 <30665819+Kanchi11@users.noreply.github.com>`. The repo must not contain private notes.
- Shell commands given to you have no inline `#` comments (zsh breaks on them).

## 7. Links

- Haven design doc (Claude Doc): https://claude.ai/artifact/597AWYF7PqoVQ7faarKMAg
- Launch write-up and demo-video script (Claude Doc): https://claude.ai/artifact/XCskSp3bkLWjdg4xGCk6q4
- Repo: https://github.com/Kanchi11/haven
- Live: https://16-58-235-58.sslip.io
- Research project: https://github.com/Kanchi11/agent-hijack (its `docs/SESSION_HANDOFF.md`)
