# Set by elemental3-deploy (elemental-deploy.auto.tfvars.json).

variable "cluster_name" {
  type = string
}

variable "libvirt_uri" {
  type = string
}

variable "pool" {
  type = string
}

variable "image_source" {
  description = "Prebuilt image: a qcow2 path on this machine (uploaded) or URL. Null when building."
  type        = string
  default     = null
}

variable "build" {
  description = "Build input: the configuration directory (gzipped tar, base64) and how to build it. Null for a prebuilt image."
  type = object({
    bundle_base64   = string
    elemental_image = string
    platform        = string
    hash            = string
    ssh_user        = string
    ssh_host        = string
    ssh_port        = number
  })
  default   = null
  sensitive = true
}
