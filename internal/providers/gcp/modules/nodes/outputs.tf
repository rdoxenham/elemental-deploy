output "kube_api" {
  description = "Kubernetes API for kubectl, reachable from api_cidrs."
  value       = "https://${local.infra.public_address}.sslip.io:6443"
}

output "ingress_host" {
  value = "${local.infra.public_address}.sslip.io"
}

output "nodes" {
  description = "Private address per node."
  value       = { for h, i in google_compute_instance.node : h => i.network_interface[0].network_ip }
}
