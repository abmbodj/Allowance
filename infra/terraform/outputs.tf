output "elastic_ip" {
  value = aws_eip.gateway.public_ip
}

output "domain" {
  description = "Point this name at elastic_ip, unless it is the sslip.io default, which resolves by itself."
  value       = local.domain
}

output "instance_id" {
  value = aws_instance.gateway.id
}

output "ecr_repository_url" {
  value = aws_ecr_repository.gateway.repository_url
}

output "deploy_role_arn" {
  value = aws_iam_role.deploy.arn
}
