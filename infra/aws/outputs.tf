output "domain" {
  value = local.domain
}

output "console_url" {
  value = "https://console.${local.domain}"
}

output "oidc_redirect_uri" {
  description = "Add this as the redirect URI of the sign-in application (GitLab, Google or another provider)."
  value       = "https://login.${local.domain}/oidc/callback"
}

output "instance_id" {
  value = aws_instance.haven.id
}

output "deploy_role_arn" {
  description = "Set as the GitHub repository variable AWS_DEPLOY_ROLE_ARN."
  value       = aws_iam_role.deploy.arn
}

output "releases_bucket" {
  description = "Set as the GitHub repository variable HAVEN_RELEASES_BUCKET."
  value       = aws_s3_bucket.releases.bucket
}
