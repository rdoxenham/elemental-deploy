# Set by elemental3-deploy from deploy.yaml (elemental-deploy.auto.tfvars.json).

variable "cluster_name" {
  type = string
}

variable "libvirt_uri" {
  type = string
}

variable "network_cidr" {
  type = string
}

variable "api_vip" {
  description = "Kubernetes API address, held by Elemental's MetalLB (apiVIPMode managed)."
  type        = string
}

variable "ingress_vip" {
  description = "Ingress address, held by MetalLB for Traefik's Service."
  type        = string
}

variable "dhcp_start" {
  description = "First DHCP address, after api_vip and ingress_vip."
  type        = string
}
