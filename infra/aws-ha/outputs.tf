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
