# One public Network Load Balancer on a reserved address for the API (6443, 9345) and the
# ingress (80, 443). Its address is the cluster's apiVIP: nodes join through it, reaching it
# through the NAT gateway. No listener preserves the client address: control planes dial the
# load balancer they back, and a preserved source would make the reply skip it. Its network
# security group filters clients (security.tf). Backends (the control planes) are added by
# the nodes module.
#
# Ingress goes to Traefik on the control planes (configured by elemental3-deploy, see
# traefik.yaml.tmpl), health-checked on its /ping entrypoint (8080).

resource "oci_core_public_ip" "lb" {
  compartment_id = var.compartment_id
  lifetime       = "RESERVED"
  display_name   = "${var.cluster_name}-lb"
  freeform_tags  = local.tags

  # The load balancer attaches the address to its own private IP.
  lifecycle {
    ignore_changes = [private_ip_id]
  }
}

resource "oci_network_load_balancer_network_load_balancer" "this" {
  compartment_id             = var.compartment_id
  display_name               = var.cluster_name
  subnet_id                  = oci_core_subnet.public.id
  is_private                 = false
  network_security_group_ids = [local.nsg["lb"]]
  freeform_tags              = local.tags

  reserved_ips {
    id = oci_core_public_ip.lb.id
  }
}

locals {
  listeners = {
    api        = { port = 6443, health = { protocol = "TCP", port = 6443, path = null } }
    supervisor = { port = 9345, health = { protocol = "TCP", port = 6443, path = null } }
    http       = { port = 80, health = { protocol = "HTTP", port = 8080, path = "/ping" } }
    https      = { port = 443, health = { protocol = "HTTP", port = 8080, path = "/ping" } }
  }
}

resource "oci_network_load_balancer_backend_set" "this" {
  for_each = local.listeners

  network_load_balancer_id = oci_network_load_balancer_network_load_balancer.this.id
  name                     = each.key
  policy                   = each.value.port == 80 || each.value.port == 443 ? "TWO_TUPLE" : "FIVE_TUPLE"
  is_preserve_source       = false

  health_checker {
    protocol           = each.value.health.protocol
    port               = each.value.health.port
    url_path           = each.value.health.path
    return_code        = each.value.health.protocol == "HTTP" ? 200 : null
    interval_in_millis = 10000
    timeout_in_millis  = 5000
    retries            = 2
  }
}

resource "oci_network_load_balancer_listener" "this" {
  for_each = local.listeners

  network_load_balancer_id = oci_network_load_balancer_network_load_balancer.this.id
  name                     = each.key
  default_backend_set_name = oci_network_load_balancer_backend_set.this[each.key].name
  port                     = each.value.port
  protocol                 = "TCP"
}
