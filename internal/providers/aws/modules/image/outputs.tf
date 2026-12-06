output "image_id" {
  description = "The AMI built for the cluster; null until the build is ready (ready_build)."
  value       = one(aws_ami.image[*].id)
}

# What elemental3-deploy follows the build with.

output "build_id" {
  value = local.build_id
}

output "build_bucket" {
  value = aws_s3_bucket.build.id
}

output "raw_key" {
  value = local.raw_key
}

output "build_instance" {
  value = aws_instance.jumphost.id
}
