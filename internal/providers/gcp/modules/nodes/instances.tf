# Nodes from the image, in the subnet without a public address. They hold no service
# account: they read no object storage and call no Google API.

locals {
  nodes          = { for n in var.nodes : n.hostname => n }
  control_planes = { for h, n in local.nodes : h => n if n.type == "server" }
  zone           = { for h, n in local.nodes : h => local.infra.zones[n.zone % length(local.infra.zones)] }

  # Machine families that boot from Hyperdisk only, and NVMe-only ones (they also require
  # gVNIC); GPU families cannot live-migrate.
  hyperdisk_families = ["c3", "c3d", "c4", "c4a", "c4d", "n4", "n4a", "g4", "a3", "a4", "a4x"]
  nvme_families      = ["c3", "c3d", "c4", "c4a", "c4d", "n4", "n4a", "g2", "g4", "a3", "a4", "a4x"]
  gpu_families       = ["g2", "g4", "a2", "a3", "a4", "a4x"]
  family             = { for h, n in local.nodes : h => split("-", n.instance_type)[0] }
}

resource "google_compute_instance" "node" {
  for_each = local.nodes

  name         = each.key
  zone         = local.zone[each.key]
  machine_type = each.value.instance_type
  tags         = [each.value.type == "server" ? local.infra.tags.control_plane : local.infra.tags.agent]
  labels = merge(local.infra.labels, {
    "elemental-pool" = each.value.pool
    "elemental-role" = each.value.type
  })

  boot_disk {
    interface = contains(local.nvme_families, local.family[each.key]) ? "NVME" : null

    initialize_params {
      image  = var.image
      size   = each.value.disk_size_gb
      type   = contains(local.hyperdisk_families, local.family[each.key]) ? "hyperdisk-balanced" : "pd-balanced"
      labels = local.infra.labels
    }
  }

  network_interface {
    subnetwork = local.infra.subnetwork
    nic_type   = "GVNIC"
  }

  # Ignition reads the user-data value of the metadata server.
  metadata = {
    user-data = lookup(var.user_data, each.key, null)
  }

  scheduling {
    on_host_maintenance = contains(local.gpu_families, local.family[each.key]) ? "TERMINATE" : "MIGRATE"
    automatic_restart   = true
  }

  # Elemental's boot chain is not signed with keys Compute Engine trusts.
  shielded_instance_config {
    enable_secure_boot = false
  }

  # Ignition only runs on first boot: a re-render (or a newer image) must not replace
  # running nodes. Upgrades are Elemental's job.
  lifecycle {
    ignore_changes = [metadata, boot_disk[0].initialize_params[0].image]

    precondition {
      condition     = contains(keys(var.user_data), each.key)
      error_message = "No rendered configuration for ${each.key}."
    }
  }
}

# A replaced instance drops out of its group and keeps the same self link, so membership is
# one resource per control plane, replaced with its instance.
resource "google_compute_instance_group_membership" "control_plane" {
  for_each = local.control_planes

  zone           = local.zone[each.key]
  instance_group = local.infra.instance_groups[local.zone[each.key]]
  instance       = google_compute_instance.node[each.key].self_link

  lifecycle {
    replace_triggered_by = [google_compute_instance.node[each.key].id]
  }
}
