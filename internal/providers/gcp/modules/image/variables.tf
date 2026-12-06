# Set by elemental3-deploy (elemental-deploy.auto.tfvars.json). The image step only runs
# with image.mode: build; prebuilt images are named in the nodes module.

variable "cluster_name" {
  type = string
}

variable "project" {
  type = string
}

variable "region" {
  type = string
}

variable "disk_size_gb" {
  description = "Size of the built image (install.yaml raw.diskSize): the target disk is as large."
  type        = number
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
  description = "ID of the build elemental3-deploy saw finish: the image is made once it is this build's."
  type        = string
  default     = ""
}

variable "jumphost_image" {
  description = "Image of the build host. Default: the newest openSUSE Leap."
  type        = string
  default     = "projects/opensuse-cloud/global/images/family/opensuse-leap"
}

variable "jumphost_machine_type" {
  description = "Build host machine type."
  type        = string
  default     = "e2-standard-4"
}
