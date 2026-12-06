# Image build, as in the AI Factory OCI module: a build host runs "elemental3 customize",
# converts the raw image to qcow2 and uploads it to a private bucket through write-only
# pre-authenticated requests (PARs), so it holds no OCI credentials; Terraform imports it as
# a custom image and switches it to UEFI. The host gets its script and configuration inline
# in its user_data and powers itself off when done.

# The Object Storage namespace is the tenancy's; asked without a compartment (with one, an empty
# result was seen with session token authentication).
data "oci_objectstorage_namespace" "this" {
  count = var.object_storage_namespace == null ? 1 : 0
}

locals {
  namespace = coalesce(var.object_storage_namespace, try(data.oci_objectstorage_namespace.this[0].namespace, ""), "unknown")

  build_id   = substr(nonsensitive(var.build.hash), 0, 12)
  image_name = "${var.cluster_name}-${local.build_id}"
  arch       = nonsensitive(var.build.platform) == "linux/arm64" ? "arm64" : "x86_64"

  jumphost_shape = coalesce(var.jumphost_shape, local.arch == "arm64" ? "VM.Standard.A1.Flex" : "VM.Standard.E5.Flex")
  jumphost_image = var.jumphost_image != null ? var.jumphost_image : try(data.oci_core_images.jumphost[0].images[0].id, null)

  object_host = "https://objectstorage.${var.region}.oraclecloud.com"
  keys = {
    qcow = "images/${local.image_name}.qcow2"
    # "done <build>" or "failed <build>", written last.
    result = "images/${local.image_name}.result"
    # The build log, uploaded every minute while it runs.
    log = "images/${local.image_name}.log"
  }
}

resource "oci_objectstorage_bucket" "build" {
  compartment_id = var.compartment_id
  namespace      = local.namespace
  name           = "${var.cluster_name}-build"
  access_type    = "NoPublicAccess"
  freeform_tags  = local.infra.tags

  lifecycle {
    precondition {
      condition     = local.namespace != "unknown"
      error_message = "The tenancy's Object Storage namespace could not be read. Check that oci os ns get shows it with the same profile."
    }
  }
}

# Objects written through PARs are not Terraform's: elemental3-deploy empties the bucket before
# it is destroyed (see BeforeImageDestroy).

# A PAR must outlive build, upload and import; the expiry is fixed per build (no drift).
resource "time_offset" "par_expiry" {
  offset_hours = 24
  triggers     = { build = local.build_id }
}

resource "oci_objectstorage_preauthrequest" "write" {
  for_each = local.keys

  namespace    = local.namespace
  bucket       = oci_objectstorage_bucket.build.name
  name         = "${local.image_name}-${each.key}-write"
  access_type  = "ObjectWrite"
  object_name  = each.value
  time_expires = time_offset.par_expiry.rfc3339
}

# Terraform reads the result and the log through these.
resource "oci_objectstorage_preauthrequest" "read" {
  for_each = { result = local.keys.result, log = local.keys.log }

  namespace    = local.namespace
  bucket       = oci_objectstorage_bucket.build.name
  name         = "${local.image_name}-${each.key}-read"
  access_type  = "ObjectRead"
  object_name  = each.value
  time_expires = time_offset.par_expiry.rfc3339
}

# The newest Oracle Linux 9 platform image for the build host's shape, without the GPU and
# minimal variants (their names carry a suffix).
data "oci_core_images" "jumphost" {
  count = var.jumphost_image == null ? 1 : 0

  compartment_id           = var.compartment_id
  operating_system         = "Oracle Linux"
  operating_system_version = "9"
  shape                    = local.jumphost_shape
  sort_by                  = "TIMECREATED"
  sort_order               = "DESC"
  state                    = "AVAILABLE"

  filter {
    name   = "display_name"
    values = ["^Oracle-Linux-9\\.[0-9]+-([0-9.]+-)?(aarch64-)?[0-9.]+-[0-9]+$"]
    regex  = true
  }
}

locals {
  build_script = templatefile("${path.module}/build.sh.tftpl", {
    build_id        = local.build_id
    elemental_image = nonsensitive(var.build.elemental_image)
    platform        = nonsensitive(var.build.platform)
    qcow_url        = "${local.object_host}${oci_objectstorage_preauthrequest.write["qcow"].access_uri}"
    result_url      = "${local.object_host}${oci_objectstorage_preauthrequest.write["result"].access_uri}"
    log_url         = "${local.object_host}${oci_objectstorage_preauthrequest.write["log"].access_uri}"
  })

  # cloud-init reads gzipped user_data; metadata is limited to 32000 bytes, in base64.
  user_data = base64gzip(templatefile("${path.module}/cloud-init.yaml.tftpl", {
    script = local.build_script
    bundle = var.build.bundle_base64
  }))
}

resource "oci_core_instance" "jumphost" {
  compartment_id      = var.compartment_id
  availability_domain = local.infra.availability_domains[0]
  display_name        = "${var.cluster_name}-build-${local.build_id}"
  shape               = local.jumphost_shape

  shape_config {
    ocpus         = var.jumphost_ocpus
    memory_in_gbs = var.jumphost_memory_gb
  }

  source_details {
    source_type             = "image"
    source_id               = local.jumphost_image
    boot_volume_size_in_gbs = 100
  }

  # Private subnet: egress through the NAT gateway, nothing comes in.
  create_vnic_details {
    subnet_id        = local.infra.private_subnet_id
    assign_public_ip = false
  }

  instance_options {
    are_legacy_imds_endpoints_disabled = true
  }

  metadata = {
    user_data = local.user_data
  }

  preserve_boot_volume = false
  freeform_tags        = merge(local.infra.tags, { "elemental-role" = "builder", "elemental-build" = local.build_id })

  # The script powers the host off when done; a new build is a new host (its name changes).
  lifecycle {
    ignore_changes = [metadata, source_details[0].source_id, state]

    precondition {
      condition     = local.jumphost_image != null
      error_message = "No Oracle Linux 9 image found for ${local.jumphost_shape}: set jumphost_image."
    }

    precondition {
      condition     = length(local.user_data) <= 31000
      error_message = "The build host's user_data is ${nonsensitive(length(local.user_data))} bytes in base64, over OCI's metadata limit: the configuration directory is too large to send inline."
    }
  }
}

# elemental3-deploy waits for the build between two applies (see WaitForBuild), reading its
# result and log through the read PARs: the first apply creates the build host; the second,
# with ready_build set to this build, imports the image.
locals {
  ready = var.ready_build == local.build_id
}

moved {
  from = oci_core_image.image
  to   = oci_core_image.image[0]
}

moved {
  from = oci_core_compute_image_capability_schema.uefi
  to   = oci_core_compute_image_capability_schema.uefi[0]
}

resource "oci_core_image" "image" {
  count = local.ready ? 1 : 0

  compartment_id = var.compartment_id
  display_name   = local.image_name
  launch_mode    = "PARAVIRTUALIZED"
  freeform_tags  = merge(local.infra.tags, { "elemental-role" = "image", "elemental-build" = local.build_id })

  image_source_details {
    source_type       = "objectStorageTuple"
    namespace_name    = local.namespace
    bucket_name       = oci_objectstorage_bucket.build.name
    object_name       = local.keys.qcow
    source_image_type = "QCOW2"
  }

  timeouts {
    create = "120m"
  }
}

# Imported images boot with BIOS firmware; the raw image has an EFI system partition only.
data "oci_core_compute_global_image_capability_schemas" "this" {}

resource "oci_core_compute_image_capability_schema" "uefi" {
  count = local.ready ? 1 : 0

  compartment_id = var.compartment_id
  display_name   = local.image_name
  image_id       = oci_core_image.image[0].id

  compute_global_image_capability_schema_version_name = data.oci_core_compute_global_image_capability_schemas.this.compute_global_image_capability_schemas[0].current_version_name

  schema_data = {
    "Compute.Firmware" = jsonencode({
      descriptorType = "enumstring"
      source         = "IMAGE"
      defaultValue   = "UEFI_64"
      values         = ["UEFI_64"]
    })
  }
}
