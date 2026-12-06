# Set by elemental3-deploy from deploy.yaml (elemental-deploy.auto.tfvars.json).

variable "cluster_name" {
  type = string
}

variable "project" {
  type = string
}

variable "region" {
  type = string
}

variable "zones" {
  description = "Zone names; empty picks the first zone_count zones of the region."
  type        = list(string)
}

variable "zone_count" {
  type = number
}

variable "vpc_cidr" {
  description = "The cluster's subnet."
  type        = string
}

variable "api_cidrs" {
  description = "CIDRs allowed to reach the Kubernetes API on the external load balancer."
  type        = list(string)
}

variable "ingress_cidrs" {
  description = "CIDRs allowed to reach ports 80 and 443 on the external load balancer."
  type        = list(string)
}

variable "control_plane_arch" {
  description = "x86_64 or arm64, from the control plane's machine type."
  type        = string
}

variable "labels" {
  type = map(string)
}
