# Bare metal: nothing to create. The machines exist (BareMetalHosts an admin enrolled in Metal3,
# provisioned by elemental3-deploy itself), and Elemental's MetalLB holds the addresses of the
# nodes' network given in deploy.yaml. This root records them.

terraform {
  required_version = ">= 1.6.0"
}

variable "api_vip" {
  type = string
}

variable "ingress_vip" {
  type = string
}

resource "terraform_data" "endpoints" {
  input = {
    api_vip     = var.api_vip
    ingress_vip = var.ingress_vip
  }
}

output "api_vip" {
  value = terraform_data.endpoints.output.api_vip
}

output "ingress_vip" {
  value = terraform_data.endpoints.output.ingress_vip
}
