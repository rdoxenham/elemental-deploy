# A generic image uploaded to the storage pool (elemental3-deploy image upload), shared by
# any number of clusters as image.id: volume:<name>.qcow2. Its own state: cluster destroys
# never touch it; image delete removes it.

variable "libvirt_uri" {
  type = string
}

variable "pool" {
  type = string
}

variable "name" {
  description = "Volume name, without the .qcow2 extension."
  type        = string
}

variable "source_path" {
  description = "The qcow2 file on the machine running elemental3-deploy; uploaded through libvirt."
  type        = string
}

resource "libvirt_volume" "image" {
  name   = "${var.name}.qcow2"
  pool   = var.pool
  source = var.source_path
}

output "image_id" {
  value = "volume:${libvirt_volume.image.name}"
}
