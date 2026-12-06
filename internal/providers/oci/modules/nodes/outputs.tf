output "kube_api" {
  description = "Kubernetes API for kubectl, reachable from api_cidrs."
  value       = "https://${local.infra.api_vip}.sslip.io:6443"
}

output "ingress_host" {
  value = "${local.infra.api_vip}.sslip.io"
}

output "nodes" {
  description = "Private address per node."
  value       = { for h, i in oci_core_instance.node : h => i.private_ip }
}
