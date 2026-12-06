# Read by elemental3-deploy (endpoints for rendering) and by the image and nodes modules
# (remote state).

output "api_vip" {
  value = google_compute_address.internal.address
}

output "public_address" {
  value = google_compute_address.external.address
}

output "control_plane_arch" {
  value = var.control_plane_arch
}

output "zones" {
  value = local.zones
}

output "network" {
  value = google_compute_network.this.id
}

output "subnetwork" {
  value = google_compute_subnetwork.this.id
}

output "instance_groups" {
  description = "Control-plane instance group per zone."
  value       = { for z, g in google_compute_instance_group.control_plane : z => g.name }
}

output "tags" {
  value = local.tags
}

output "labels" {
  value = local.labels
}

output "nat_address" {
  value = google_compute_address.nat.address
}
