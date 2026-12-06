# Set by elemental3-deploy from deploy.yaml and the rendered configuration
# (elemental-deploy.auto.tfvars.json).

variable "region" {
  type = string
}

variable "image" {
  description = "A specific AMI (id), or the newest AMI per architecture matching name and owner."
  type = object({
    id    = optional(string)
    owner = optional(string)
    name  = optional(string)
  })

  validation {
    condition     = var.image.id != null || (var.image.owner != null && var.image.name != null)
    error_message = "Set image.id, or image.owner and image.name."
  }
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
  }))
}

variable "user_data" {
  description = "Base64 gzipped Ignition config per hostname."
  type        = map(string)
  sensitive   = true
}

variable "tags" {
  type = map(string)
}

variable "cluster_config" {
  description = "Shared cluster configuration (Ignition), when the nodes fetch it from the config bucket because it does not fit their user data. Null: everything is in the user data."
  type        = string
  default     = null
  sensitive   = true
}
