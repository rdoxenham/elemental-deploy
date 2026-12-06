# Read by elemental3-deploy (endpoints for rendering) and by the nodes module (remote state).

output "api_vip" {
  value = local.api_vip
}

output "api_host" {
  value = aws_lb.api.dns_name
}

output "public_host" {
  value = aws_lb.public.dns_name
}

output "public_address" {
  description = "The public load balancer's first Elastic IP (network.hostnames: sslip), else empty."
  value       = var.public_eips ? aws_eip.public_lb[0].public_ip : ""
}

output "control_plane_arch" {
  value = contains(data.aws_ec2_instance_type.control_plane.supported_architectures, "arm64") ? "arm64" : "x86_64"
}

output "zones" {
  value = local.zones
}

output "private_subnet_ids" {
  value = aws_subnet.private[*].id
}

output "node_security_group_id" {
  value = aws_security_group.nodes.id
}

output "target_groups" {
  value = { for k, tg in aws_lb_target_group.this : k => { arn = tg.arn, port = tg.port } }
}

output "tags" {
  value = local.tags
}

output "vpc_id" {
  value = aws_vpc.this.id
}

output "public_subnet_ids" {
  value = aws_subnet.public[*].id
}

output "config_bucket" {
  description = "Bucket of the shared cluster configuration, when it does not fit the user data."
  value       = aws_s3_bucket.config.id
}

output "node_instance_profile" {
  value = aws_iam_instance_profile.node.name
}
