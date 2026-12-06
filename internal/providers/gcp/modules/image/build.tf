# Image build, as in the AI Factory GCP module: a build host runs "elemental3 customize" and
# writes the raw image onto a blank disk attached to it; Terraform snapshots the disk and
# makes an image of it. The build host holds no service account and needs no bucket. It gets
# its script and the configuration in its metadata, and powers itself off when done (it is
# only needed again for the next build).

locals {
  build_id   = substr(nonsensitive(var.build.hash), 0, 12)
  image_name = "${var.cluster_name}-${local.build_id}"
  # The first cluster zone at the time of the build. A build keeps its zone (ignore_changes
  # below): changing cloud.zones, e.g. after a stockout, must not rebuild the image. The next
  # build uses the zones of then.
  zone = local.infra.zones[0]

  build_script = templatefile("${path.module}/build.sh.tftpl", {
    build_id        = local.build_id
    elemental_image = nonsensitive(var.build.elemental_image)
    platform        = nonsensitive(var.build.platform)
    device_name     = "image-target"
  })
}

# The blank disk the raw image is written onto: a new build gets a new disk.
resource "google_compute_disk" "target" {
  name   = "${var.cluster_name}-image-${local.build_id}"
  zone   = local.zone
  type   = "pd-balanced"
  size   = var.disk_size_gb
  labels = merge(local.infra.labels, { "elemental-role" = "image", "elemental-build" = local.build_id })

  lifecycle {
    ignore_changes = [zone]
  }
}

resource "google_compute_instance" "jumphost" {
  name         = "${var.cluster_name}-build-${local.build_id}"
  zone         = local.zone
  machine_type = var.jumphost_machine_type
  labels       = merge(local.infra.labels, { "elemental-role" = "builder", "elemental-build" = local.build_id })

  boot_disk {
    initialize_params {
      image = var.jumphost_image
      size  = 100
      type  = "pd-balanced"
    }
  }

  attached_disk {
    source      = google_compute_disk.target.self_link
    device_name = "image-target"
    mode        = "READ_WRITE"
  }

  # No public address: Cloud NAT is the way out, and nothing comes in.
  network_interface {
    subnetwork = local.infra.subnetwork
  }

  # The guest agent runs startup-script as root at every boot (the script builds once). The
  # configuration carries the cluster's secrets: only the build host's root reads it from
  # the metadata server.
  metadata = {
    startup-script   = local.build_script
    elemental-config = var.build.bundle_base64
  }


  lifecycle {
    ignore_changes = [boot_disk[0].initialize_params[0].image, metadata, zone]

    precondition {
      condition     = length(var.build.bundle_base64) <= 262144
      error_message = "The configuration directory is ${nonsensitive(length(var.build.bundle_base64))} bytes in base64, over the 262144 bytes a GCE metadata value holds."
    }
  }
}

# elemental3-deploy waits for the build between two applies (see WaitForBuild), reading the
# build host's serial console: the first apply creates it; the second, with ready_build set to
# this build, snapshots the disk and makes the image.
locals {
  ready = var.ready_build == local.build_id
}

moved {
  from = google_compute_snapshot.image
  to   = google_compute_snapshot.image[0]
}

moved {
  from = google_compute_image.image
  to   = google_compute_image.image[0]
}

# A snapshot can be taken of a disk that is still attached; an image cannot without force.
resource "google_compute_snapshot" "image" {
  count = local.ready ? 1 : 0

  name              = local.image_name
  source_disk       = google_compute_disk.target.self_link
  zone              = local.zone
  storage_locations = [var.region]
  labels            = merge(local.infra.labels, { "elemental-role" = "image", "elemental-build" = local.build_id })

  timeouts {
    create = "30m"
  }

  lifecycle {
    ignore_changes = [zone]
  }
}

resource "google_compute_image" "image" {
  count = local.ready ? 1 : 0

  name              = local.image_name
  description       = "Elemental image of ${var.cluster_name}, build ${local.build_id}"
  source_snapshot   = google_compute_snapshot.image[0].self_link
  storage_locations = [var.region]
  labels            = merge(local.infra.labels, { "elemental-role" = "image", "elemental-build" = local.build_id })

  # The raw image has an EFI system partition only.
  guest_os_features {
    type = "UEFI_COMPATIBLE"
  }

  guest_os_features {
    type = "GVNIC"
  }

  guest_os_features {
    type = "VIRTIO_SCSI_MULTIQUEUE"
  }

  timeouts {
    create = "60m"
  }
}
