# Set by elemental3-deploy from deploy.yaml and the rendered configuration
# (elemental-deploy.auto.tfvars.json).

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

variable "image_id" {
  description = "Image OCID every node boots."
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
    shape = object({
      name      = string
      ocpus     = number
      memory_gb = number
    })
  }))
}

variable "user_data" {
  description = "Base64 Ignition config per hostname."
  type        = map(string)
  sensitive   = true
}
