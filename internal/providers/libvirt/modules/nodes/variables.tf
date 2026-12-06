# Set by elemental3-deploy from deploy.yaml and the configuration
# (elemental-deploy.auto.tfvars.json).

variable "libvirt_uri" {
  type = string
}

variable "pool" {
  type = string
}

variable "ignition_pool" {
  description = "Pool of the Ignition files; with SELinux, a directory labelled virt_content_t."
  type        = string
}

variable "firmware" {
  description = "UEFI code file on the libvirt host."
  type        = string
}

variable "nvram_template" {
  description = "UEFI variables template on the libvirt host."
  type        = string
}

variable "base_volume" {
  description = "Volume in the pool the node disks are copies of (output of the image module)."
  type        = string
}

variable "nodes" {
  type = list(object({
    hostname      = string
    pool          = string
    type          = string
    init          = bool
    instance_type = string
    disk_size_gb  = number
    zone          = number
    vcpus         = number
    memory_mib    = number
  }))
}

variable "user_data" {
  description = "Ignition config per hostname."
  type        = map(string)
  sensitive   = true
}
