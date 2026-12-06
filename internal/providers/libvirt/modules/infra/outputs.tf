# Read by elemental3-deploy (endpoints) and by the nodes module (remote state).

output "api_vip" {
  value = var.api_vip
}

output "ingress_vip" {
  value = var.ingress_vip
}

output "network_id" {
  value = libvirt_network.this.id
}
