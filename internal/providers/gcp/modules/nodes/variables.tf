# Set by elemental3-deploy from deploy.yaml and the rendered configuration
# (elemental-deploy.auto.tfvars.json).

variable "project" {
  type = string
}

variable "region" {
  type = string
}

variable "image" {
  description = "Image every node boots: a name, self link or family path."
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
  }))
}

variable "user_data" {
  description = "Ignition config per hostname."
  type        = map(string)
  sensitive   = true
}
