# Network security groups carry every inbound rule. The load balancer's group filters
# clients: api_cidrs (6443), ingress_cidrs (80, 443) and the nodes' NAT address (every
# port: nodes join through the load balancer). Nodes accept the load balancer's traffic (from
# the public subnet) and everything from each other.

resource "oci_core_network_security_group" "this" {
  for_each = toset(["lb", "control_plane", "agent"])

  compartment_id = var.compartment_id
  vcn_id         = oci_core_vcn.this.id
  display_name   = "${var.cluster_name}-${replace(each.key, "_", "-")}"
  freeform_tags  = local.tags
}

locals {
  nsg = { for k, g in oci_core_network_security_group.this : k => g.id }

  # Rule keys must be known when planning: the NAT address is not, so it is keyed "nat".
  nat_cidr = "${oci_core_nat_gateway.this.nat_ip}/32"
  rules = merge(
    { for c in var.api_cidrs : "lb-6443-${c}" => { nsg = "lb", port = 6443, source = c, source_type = "CIDR_BLOCK" } },
    { for p in setproduct([80, 443], var.ingress_cidrs) : "lb-${p[0]}-${p[1]}" => { nsg = "lb", port = p[0], source = p[1], source_type = "CIDR_BLOCK" } },
    { for port in [6443, 9345, 80, 443] : "lb-${port}-nat" => { nsg = "lb", port = port, source = local.nat_cidr, source_type = "CIDR_BLOCK" } },
    { for port in [6443, 9345, 80, 443, 8080] : "control_plane-${port}-lb" => {
      nsg = "control_plane", port = port, source = local.public_subnet_cidr, source_type = "CIDR_BLOCK"
    } },
    { for pair in setproduct(["control_plane", "agent"], ["control_plane", "agent"]) : "${pair[0]}-all-${pair[1]}" => {
      nsg = pair[0], port = null, source = local.nsg[pair[1]], source_type = "NETWORK_SECURITY_GROUP"
    } },
  )
}

resource "oci_core_network_security_group_security_rule" "this" {
  for_each = local.rules

  network_security_group_id = local.nsg[each.value.nsg]
  direction                 = "INGRESS"
  protocol                  = each.value.port == null ? "all" : "6"
  source                    = each.value.source
  source_type               = each.value.source_type
  description               = each.key

  dynamic "tcp_options" {
    for_each = each.value.port == null ? [] : [1]

    content {
      destination_port_range {
        min = each.value.port
        max = each.value.port
      }
    }
  }
}
