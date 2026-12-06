# Set by elemental3-deploy from deploy.yaml (elemental-deploy.auto.tfvars.json).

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

variable "zones" {
  description = "Availability domains as ad-1, ad-2, ad-3; empty picks the first zone_count of the region."
  type        = list(string)
}

variable "zone_count" {
  type = number
}

variable "vpc_cidr" {
  type = string
}

variable "api_cidrs" {
  description = "CIDRs allowed to reach the Kubernetes API on the load balancer."
  type        = list(string)
}

variable "ingress_cidrs" {
  description = "CIDRs allowed to reach ports 80 and 443 on the load balancer."
  type        = list(string)
}

variable "control_plane_arch" {
  description = "x86_64 or arm64, from the control plane's shape."
  type        = string
}

variable "tags" {
  type = map(string)
}
