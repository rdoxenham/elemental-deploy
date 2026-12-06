# Nodes from the image, in the private subnet without a public address. Within an
# availability domain, the nodes of a pool spread over its three fault domains.

locals {
  nodes          = { for n in var.nodes : n.hostname => n }
  control_planes = { for h, n in local.nodes : h => n if n.type == "server" }
  zone_count     = length(local.infra.availability_domains)

  # Index of a node in its pool, from its hostname (<cluster>-<pool>-NN).
  index = { for h, n in local.nodes : h => tonumber(regex("-([0-9]+)$", h)[0]) - 1 }

  # Every control-plane node is a backend of every listener.
  backends = merge([
    for set, port in local.infra.backend_sets : {
      for h in keys(local.control_planes) : "${set}/${h}" => { set = set, port = port, hostname = h }
    }
  ]...)
}

resource "oci_core_instance" "node" {
  for_each = local.nodes

  compartment_id      = var.compartment_id
  availability_domain = local.infra.availability_domains[each.value.zone % local.zone_count]
  fault_domain        = "FAULT-DOMAIN-${floor(local.index[each.key] / local.zone_count) % 3 + 1}"
  display_name        = each.key
  shape               = each.value.shape.name

  dynamic "shape_config" {
    for_each = each.value.shape.ocpus > 0 ? [1] : []

    content {
      ocpus         = each.value.shape.ocpus
      memory_in_gbs = each.value.shape.memory_gb
    }
  }

  source_details {
    source_type             = "image"
    source_id               = var.image_id
    boot_volume_size_in_gbs = each.value.disk_size_gb
  }

  create_vnic_details {
    subnet_id        = local.infra.private_subnet_id
    assign_public_ip = false
    nsg_ids          = [local.infra.nsg_ids[each.value.type == "server" ? "control_plane" : "agent"]]
    display_name     = each.key
  }

  # Ignition reads user_data from the v2 metadata endpoints.
  instance_options {
    are_legacy_imds_endpoints_disabled = true
  }

  metadata = {
    user_data = lookup(var.user_data, each.key, null)
  }

  preserve_boot_volume = false
  freeform_tags = merge(local.infra.tags, {
    "elemental-pool" = each.value.pool
    "elemental-role" = each.value.type
  })

  # Ignition only runs on first boot: a re-render (or a newer image, which OCI would swap
  # in place) must not touch running nodes. Upgrades are Elemental's job.
  lifecycle {
    ignore_changes = [metadata, source_details[0].source_id]

    precondition {
      condition     = contains(keys(var.user_data), each.key)
      error_message = "No rendered configuration for ${each.key}."
    }
  }
}

resource "oci_network_load_balancer_backend" "control_plane" {
  for_each = local.backends

  network_load_balancer_id = local.infra.load_balancer_id
  backend_set_name         = each.value.set
  target_id                = oci_core_instance.node[each.value.hostname].id
  port                     = each.value.port
}

# Elemental images have an EFI system partition only, and an imported image boots with BIOS
# unless its capability schema says UEFI (image upload and the image module set it; OCI refuses
# a firmware override at launch). A warning only: an image shared from another compartment (or
# a marketplace listing) has its schema where this cannot see it.
check "image_boots_uefi" {
  data "oci_core_compute_image_capability_schemas" "image" {
    compartment_id = var.compartment_id
    image_id       = var.image_id
  }

  assert {
    condition     = length(data.oci_core_compute_image_capability_schemas.image.compute_image_capability_schemas) > 0
    error_message = "Image ${var.image_id} has no capability schema in this compartment: if it was imported without one, it boots with BIOS and the nodes do not start. Run image upload for it again (it adds the UEFI schema)."
  }
}
