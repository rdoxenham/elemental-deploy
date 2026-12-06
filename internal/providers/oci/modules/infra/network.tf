# A VCN with a public subnet (load balancer) and a private subnet (nodes, no public
# address, egress through the NAT gateway). Subnets are regional: they span every
# availability domain. Access is controlled by network security groups (security.tf); the
# default security list only allows egress and ICMP "fragmentation needed".

# Availability domain names carry a tenancy prefix ("KiWy:EU-FRANKFURT-1-AD-1"); zones are
# their short names (ad-1).
data "oci_identity_availability_domains" "this" {
  compartment_id = var.compartment_id
}

locals {
  tags = merge(var.tags, {
    "elemental-cluster"    = var.cluster_name
    "elemental-managed-by" = "elemental-deploy"
  })

  ad_names = {
    for ad in data.oci_identity_availability_domains.this.availability_domains :
    lower(regex("AD-[0-9]+$", upper(ad.name))) => ad.name
  }
  zones = length(var.zones) > 0 ? var.zones : slice(sort(keys(local.ad_names)), 0, min(var.zone_count, length(local.ad_names)))

  public_subnet_cidr  = cidrsubnet(var.vpc_cidr, 1, 0)
  private_subnet_cidr = cidrsubnet(var.vpc_cidr, 1, 1)
}

resource "terraform_data" "zones" {
  lifecycle {
    precondition {
      condition     = alltrue([for z in local.zones : contains(keys(local.ad_names), z)])
      error_message = "cloud.zones ${jsonencode(local.zones)}: the availability domains of ${var.region} are ${jsonencode(sort(keys(local.ad_names)))}."
    }
  }
}

resource "oci_core_vcn" "this" {
  compartment_id = var.compartment_id
  display_name   = var.cluster_name
  cidr_blocks    = [var.vpc_cidr]
  freeform_tags  = local.tags
}

# The default list ships with SSH open to the internet: egress only, plus ICMP 3/4 for
# path MTU discovery (VCN frames are 9000 bytes, internet paths 1500).
resource "oci_core_default_security_list" "this" {
  manage_default_resource_id = oci_core_vcn.this.default_security_list_id
  display_name               = "${var.cluster_name}-default"
  freeform_tags              = local.tags

  egress_security_rules {
    destination      = "0.0.0.0/0"
    destination_type = "CIDR_BLOCK"
    protocol         = "all"
  }

  ingress_security_rules {
    source      = "0.0.0.0/0"
    source_type = "CIDR_BLOCK"
    protocol    = "1"

    icmp_options {
      type = 3
      code = 4
    }
  }
}

resource "oci_core_internet_gateway" "this" {
  compartment_id = var.compartment_id
  vcn_id         = oci_core_vcn.this.id
  display_name   = var.cluster_name
  freeform_tags  = local.tags
}

# Egress of the private subnet. Nodes also reach the load balancer's public address (the
# apiVIP) through it.
resource "oci_core_nat_gateway" "this" {
  compartment_id = var.compartment_id
  vcn_id         = oci_core_vcn.this.id
  display_name   = var.cluster_name
  freeform_tags  = local.tags
}

resource "oci_core_route_table" "public" {
  compartment_id = var.compartment_id
  vcn_id         = oci_core_vcn.this.id
  display_name   = "${var.cluster_name}-public"
  freeform_tags  = local.tags

  route_rules {
    destination       = "0.0.0.0/0"
    destination_type  = "CIDR_BLOCK"
    network_entity_id = oci_core_internet_gateway.this.id
  }
}

resource "oci_core_route_table" "private" {
  compartment_id = var.compartment_id
  vcn_id         = oci_core_vcn.this.id
  display_name   = "${var.cluster_name}-private"
  freeform_tags  = local.tags

  route_rules {
    destination       = "0.0.0.0/0"
    destination_type  = "CIDR_BLOCK"
    network_entity_id = oci_core_nat_gateway.this.id
  }
}

resource "oci_core_subnet" "public" {
  compartment_id             = var.compartment_id
  vcn_id                     = oci_core_vcn.this.id
  display_name               = "${var.cluster_name}-public"
  cidr_block                 = local.public_subnet_cidr
  route_table_id             = oci_core_route_table.public.id
  prohibit_public_ip_on_vnic = false
  freeform_tags              = local.tags

  depends_on = [oci_core_default_security_list.this]
}

resource "oci_core_subnet" "private" {
  compartment_id             = var.compartment_id
  vcn_id                     = oci_core_vcn.this.id
  display_name               = "${var.cluster_name}-private"
  cidr_block                 = local.private_subnet_cidr
  route_table_id             = oci_core_route_table.private.id
  prohibit_public_ip_on_vnic = true
  freeform_tags              = local.tags

  depends_on = [oci_core_default_security_list.this]
}
