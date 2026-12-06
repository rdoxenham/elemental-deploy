# The infra root module lives next to this one (see internal/providers).
data "terraform_remote_state" "infra" {
  backend = "local"

  config = {
    path = "${path.module}/../infra/terraform.tfstate"
  }
}

locals {
  infra = data.terraform_remote_state.infra.outputs
  nodes = { for n in var.nodes : n.hostname => n }
}

# A copy-on-write disk on the base volume; it has the base volume's size.
resource "libvirt_volume" "disk" {
  for_each = local.nodes

  name             = "${each.key}.qcow2"
  pool             = var.pool
  base_volume_name = var.base_volume
  base_volume_pool = var.pool
}

# Ignition reads it from QEMU's fw_cfg (ignition.platform.id=qemu).
resource "libvirt_ignition" "node" {
  for_each = local.nodes

  name    = "${each.key}.ign"
  pool    = var.ignition_pool
  content = var.user_data[each.key]

  # Ignition only runs on first boot: a re-render must not replace running nodes.
  lifecycle {
    ignore_changes = [content]
  }
}

resource "libvirt_domain" "node" {
  for_each = local.nodes

  name      = each.key
  vcpu      = each.value.vcpus
  memory    = each.value.memory_mib
  machine   = "q35"
  firmware  = var.firmware
  autostart = true

  nvram {
    file     = "/var/lib/libvirt/qemu/nvram/${each.key}_VARS.fd"
    template = var.nvram_template
  }

  cpu {
    mode = "host-passthrough"
  }

  coreos_ignition = libvirt_ignition.node[each.key].id

  disk {
    volume_id = libvirt_volume.disk[each.key].id
  }

  network_interface {
    network_id = local.infra.network_id
    hostname   = each.key
  }

  console {
    type        = "pty"
    target_port = "0"
    target_type = "serial"
  }

  lifecycle {
    ignore_changes = [coreos_ignition]
  }
}
