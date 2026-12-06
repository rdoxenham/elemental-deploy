output "nodes" {
  description = "Node domains on the libvirt host (virsh console <name> for the serial console)."
  value       = keys(libvirt_domain.node)
}

output "kube_api" {
  value = "https://${local.infra.api_vip}:6443"
}

output "ingress_address" {
  value = local.infra.ingress_vip
}
