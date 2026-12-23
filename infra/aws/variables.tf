variable "region" {
  description = "AWS region. Accounts on AWS's new experience may use only their home region: find it with aws configure get region."
  type        = string
  default     = "us-east-1"
}

variable "instance_type" {
  description = "One small Arm instance runs the control plane, one node agent and the router."
  type        = string
  default     = "t4g.small"
}

variable "oidc_issuer" {
  description = "OpenID Connect provider people sign in with: https://gitlab.com (free, no card), https://accounts.google.com, or any other."
  type        = string
  default     = "https://gitlab.com"
  validation {
    condition     = can(regex("^https://[^/]+", var.oidc_issuer))
    error_message = "The issuer must be an https:// address."
  }
}

variable "domain" {
  description = "Apps are served at <app>.<domain>. Leave empty to use <public-ip>.sslip.io, a free wildcard DNS name."
  type        = string
  default     = ""
}

variable "acme_email" {
  description = "Email for Let's Encrypt certificate notices."
  type        = string
}

variable "alert_email" {
  description = "Where budget alerts are sent."
  type        = string
}

variable "budget_alerts_usd" {
  description = "Monthly spend (before credits) that triggers an email."
  type        = list(number)
  default     = [25, 50, 100]
}

variable "github_repo_ids" {
  description = "The repository in GitHub's id form, owner@owner_id/name@repo_id, as its OIDC tokens name it."
  type        = string
  default     = "Kanchi11@30665819/haven@1499496205"
}

variable "github_repo" {
  description = "owner/name of the repository allowed to deploy, from its main branch only."
  type        = string
  default     = "Kanchi11/haven"
}

variable "sleep_after" {
  description = "Idle time before an app is scaled to zero."
  type        = string
  default     = "15m"
}
