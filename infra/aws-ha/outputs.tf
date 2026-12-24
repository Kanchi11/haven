output "url" {
  description = "Point *.<domain> at this name (CNAME), then open http://console.<domain>."
  value       = aws_lb.edge.dns_name
}

output "control_plane_internal_url" {
  value = "http://${aws_lb.cp.dns_name}:8090"
}

output "database" {
  value = aws_db_instance.main.address
}

output "image_repository" {
  value = aws_ecr_repository.haven.repository_url
}

output "dashboard" {
  value = "https://${var.region}.console.aws.amazon.com/cloudwatch/home?region=${var.region}#dashboards/dashboard/${aws_cloudwatch_dashboard.haven.dashboard_name}"
}

output "group" {
  value = aws_autoscaling_group.nodes.name
}

output "leader_target_group" {
  description = "The internal load balancer's target group: its one healthy target is the leading control plane."
  value       = aws_lb_target_group.cp.arn
}
