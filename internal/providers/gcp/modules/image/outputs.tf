output "image_id" {
  description = "The image built for the cluster; null until the build is ready (ready_build)."
  value       = one(google_compute_image.image[*].self_link)
}

# What elemental3-deploy follows the build with.

output "build_id" {
  value = local.build_id
}

output "build_instance" {
  value = google_compute_instance.jumphost.name
}

output "build_zone" {
  value = google_compute_instance.jumphost.zone
}
