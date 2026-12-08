# NICo: nothing to create. The machines exist (servers NICo discovered, provisioned as instances
# by elemental3-deploy itself through NICo's REST API), and Elemental's MetalLB holds the
# addresses of the nodes' network given in deploy.yaml. This root records them, and where the
# nodes fetch the shared cluster configuration (empty: it is in their user data).

terraform {
  required_version = ">= 1.6.0"
}

variable "api_vip" {
  type = string
}

variable "ingress_vip" {
  type = string
}

variable "cluster_config_url" {
  type    = string
  default = ""
}

resource "terraform_data" "endpoints" {
  input = {
    api_vip            = var.api_vip
    ingress_vip        = var.ingress_vip
    cluster_config_url = var.cluster_config_url
  }
}

output "api_vip" {
  value = terraform_data.endpoints.output.api_vip
}

output "ingress_vip" {
  value = terraform_data.endpoints.output.ingress_vip
}

output "cluster_config_url" {
  value = terraform_data.endpoints.output.cluster_config_url
}
