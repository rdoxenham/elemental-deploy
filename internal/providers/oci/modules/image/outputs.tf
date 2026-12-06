output "image_id" {
  description = "The image built for the cluster; null until the build is ready (ready_build)."
  value       = one(oci_core_image.image[*].id)

  # Nodes must not boot it before it is UEFI.
  depends_on = [oci_core_compute_image_capability_schema.uefi]
}

# What elemental3-deploy follows the build with, and empties the bucket with.

output "build_id" {
  value = local.build_id
}

output "namespace" {
  value = local.namespace
}

output "bucket" {
  value = oci_objectstorage_bucket.build.name
}

output "result_url" {
  description = "Read PAR of the build's result: a credential."
  value       = "${local.object_host}${oci_objectstorage_preauthrequest.read["result"].access_uri}"
  sensitive   = true
}

output "log_url" {
  description = "Read PAR of the build's log: a credential."
  value       = "${local.object_host}${oci_objectstorage_preauthrequest.read["log"].access_uri}"
  sensitive   = true
}
