# Read by elemental3-deploy (endpoints for rendering) and by the image and nodes modules
# (remote state).

output "api_vip" {
  description = "The load balancer's reserved public address."
  value       = oci_core_public_ip.lb.ip_address
}

output "control_plane_arch" {
  value = var.control_plane_arch
}

output "availability_domains" {
  description = "Full names of the cluster's availability domains, in zone order."
  value       = [for z in local.zones : local.ad_names[z]]
}

output "private_subnet_id" {
  value = oci_core_subnet.private.id
}

output "nsg_ids" {
  value = { control_plane = local.nsg["control_plane"], agent = local.nsg["agent"] }
}

output "load_balancer_id" {
  value = oci_network_load_balancer_network_load_balancer.this.id
}

output "backend_sets" {
  description = "Backend set name and port of every listener."
  value       = { for k, v in local.listeners : oci_network_load_balancer_backend_set.this[k].name => v.port }
}

output "tags" {
  value = local.tags
}

output "nat_address" {
  value = oci_core_nat_gateway.this.nat_ip
}
