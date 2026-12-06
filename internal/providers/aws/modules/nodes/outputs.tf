output "kube_api" {
  description = "Kubernetes API for kubectl, reachable from api_cidrs."
  value       = "https://${local.infra.public_host}:6443"
}

output "ingress_host" {
  value = try(local.infra.public_address, "") != "" ? "${local.infra.public_address}.sslip.io" : local.infra.public_host
}

output "nodes" {
  description = "Private address per node."
  value       = { for h, i in aws_instance.node : h => i.private_ip }
}
