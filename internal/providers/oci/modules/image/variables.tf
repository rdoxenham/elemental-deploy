# Set by elemental3-deploy (elemental-deploy.auto.tfvars.json). The image step only runs
# with image.mode: build; prebuilt images are image OCIDs.

variable "cluster_name" {
  type = string
}

variable "compartment_id" {
  type = string
}

variable "region" {
  type = string
}

variable "profile" {
  description = "Profile of ~/.oci/config."
  type        = string
  default     = "DEFAULT"
}

variable "auth" {
  description = "ApiKey, or SecurityToken for a session token profile (oci session authenticate)."
  type        = string
  default     = "ApiKey"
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
  description = "ID of the build elemental3-deploy saw finish: the image is imported once it is this build's."
  type        = string
  default     = ""
}

variable "object_storage_namespace" {
  description = "The tenancy's Object Storage namespace (oci os ns get). Default: looked up."
  type        = string
  default     = null
}

variable "jumphost_image" {
  description = "Image OCID of the build host. Default: the newest Oracle Linux 9 for its shape."
  type        = string
  default     = null
}

variable "jumphost_shape" {
  description = "Build host shape (a flex shape, sized by jumphost_ocpus and jumphost_memory_gb). Default: VM.Standard.E5.Flex (x86_64) or VM.Standard.A1.Flex (arm64)."
  type        = string
  default     = null
}

variable "jumphost_ocpus" {
  type    = number
  default = 2
}

variable "jumphost_memory_gb" {
  type    = number
  default = 16
}
