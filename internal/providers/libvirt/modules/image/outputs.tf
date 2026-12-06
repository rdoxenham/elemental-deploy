output "image_id" {
  description = "Name of the base volume in the pool."
  value       = local.building ? terraform_data.build[0].output.volume : libvirt_volume.prebuilt[0].name
}
