# The base volume nodes boot from (copy-on-write): a prebuilt qcow2 uploaded to the pool, or
# an image built on the libvirt host with "elemental3 customize" (a new build per
# configuration change, named after its hash).

resource "libvirt_volume" "prebuilt" {
  count = var.image_source != null ? 1 : 0

  name   = "${var.cluster_name}-base.qcow2"
  pool   = var.pool
  source = var.image_source
}

locals {
  building     = var.image_source == null
  build_volume = local.building ? "${var.cluster_name}-${substr(try(nonsensitive(var.build.hash), ""), 0, 12)}.qcow2" : null
}

resource "terraform_data" "build" {
  count = local.building ? 1 : 0

  triggers_replace = nonsensitive(var.build.hash)

  # Destroy-time provisioners can only use self.
  input = {
    volume   = local.build_volume
    pool     = var.pool
    ssh_user = nonsensitive(var.build.ssh_user)
    ssh_host = nonsensitive(var.build.ssh_host)
    ssh_port = nonsensitive(var.build.ssh_port)
  }

  connection {
    type    = "ssh"
    user    = self.input.ssh_user
    host    = self.input.ssh_host
    port    = self.input.ssh_port
    agent   = true
    timeout = "2m"
  }

  # The configuration contains the cluster's secrets: readable by the SSH user only.
  provisioner "file" {
    content     = var.build.bundle_base64
    destination = "/tmp/${local.build_volume}.config.b64"
  }

  provisioner "file" {
    content = templatefile("${path.module}/build.sh.tftpl", {
      volume          = local.build_volume
      pool            = var.pool
      elemental_image = nonsensitive(var.build.elemental_image)
      platform        = nonsensitive(var.build.platform)
    })
    destination = "/tmp/${local.build_volume}.build.sh"
  }

  provisioner "remote-exec" {
    inline = [
      "chmod 600 /tmp/${local.build_volume}.config.b64",
      "bash /tmp/${local.build_volume}.build.sh",
    ]
  }

  provisioner "remote-exec" {
    when = destroy
    inline = [
      "virsh -c qemu:///system vol-delete --pool ${self.input.pool} ${self.input.volume} || true",
    ]
  }
}
