# Set by elemental3-deploy (elemental-deploy.auto.tfvars.json). The image step only runs
# with image.mode: build; prebuilt AMIs are looked up by the nodes module.

variable "cluster_name" {
  type = string
}

variable "region" {
  type = string
}

variable "build" {
  description = "Build input: the configuration directory (gzipped tar, base64), the Elemental image and the target platform."
  type = object({
    bundle_base64   = string
    elemental_image = string
    platform        = string
    hash            = string
  })
  sensitive = true
}

variable "ready_build" {
  description = "ID of the build whose raw image elemental3-deploy found uploaded: the image is imported once it is this build's."
  type        = string
  default     = ""
}

variable "jumphost_image" {
  description = "AMI of the build host. Default: the newest openSUSE Leap 16 of the build architecture (an AWS Marketplace image: accept its terms once)."
  type        = string
  default     = null
}

variable "jumphost_instance_type" {
  description = "Build host instance type. Default: c6i.xlarge (x86_64) or c6g.xlarge (arm64)."
  type        = string
  default     = null
}
