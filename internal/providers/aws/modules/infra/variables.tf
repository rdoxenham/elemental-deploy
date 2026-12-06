# Set by elemental3-deploy from deploy.yaml (elemental-deploy.auto.tfvars.json).

variable "cluster_name" {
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
  type = string
}

variable "api_cidrs" {
  description = "CIDRs allowed to reach the Kubernetes API on the public load balancer."
  type        = list(string)
}

variable "ingress_cidrs" {
  description = "CIDRs allowed to reach ports 80 and 443 on the public load balancer."
  type        = list(string)
}

variable "public_eips" {
  description = "Give the public load balancer an Elastic IP per zone (network.hostnames: sslip)."
  type        = bool
  default     = false
}

variable "control_plane_instance_type" {
  description = "Only read to find the control plane's architecture."
  type        = string
}

variable "tags" {
  type = map(string)
}
