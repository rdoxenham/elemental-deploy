# Image build, as in the AI Factory AWS module: a build host runs "elemental3 customize" and
# uploads the raw image to a private bucket; once elemental3-deploy saw it there, Terraform
# imports it as an EBS snapshot and registers an AMI. The host gets its script and configuration inline in user_data and
# stops itself when done (it is only needed again for the next build).

locals {
  build_id = substr(nonsensitive(var.build.hash), 0, 12)
  ami_name = "${var.cluster_name}-${local.build_id}"
  raw_key  = "images/${local.ami_name}.raw"
  arch     = nonsensitive(var.build.platform) == "linux/arm64" ? "arm64" : "x86_64"

  jumphost_instance_type = coalesce(var.jumphost_instance_type, local.arch == "arm64" ? "c6g.xlarge" : "c6i.xlarge")
  jumphost_ami_id        = var.jumphost_image != null ? var.jumphost_image : data.aws_ami.jumphost[0].id

  build_script = templatefile("${path.module}/build.sh.tftpl", {
    elemental_image = nonsensitive(var.build.elemental_image)
    platform        = nonsensitive(var.build.platform)
    region          = var.region
    bucket          = aws_s3_bucket.build.id
    raw_key         = local.raw_key
    awscli_arch     = local.arch == "arm64" ? "aarch64" : "x86_64"
  })

  # The configuration carries the cluster's secrets: mode 0600. cloud-init accepts gzipped
  # user_data; EC2 counts the bytes before base64.
  user_data = base64gzip(templatefile("${path.module}/cloud-init.yaml.tftpl", {
    script = local.build_script
    bundle = var.build.bundle_base64
  }))
  user_data_bytes = floor(length(local.user_data) * 3 / 4) - length(regexall("=", local.user_data))
}

# openSUSE Leap 16, published on the AWS Marketplace by the openSUSE project: the account
# must accept the listing terms once, or the apply fails with OptInRequired.
data "aws_ami" "jumphost" {
  count = var.jumphost_image == null ? 1 : 0

  most_recent = true
  owners      = ["679593333241"]

  filter {
    name   = "name"
    values = ["openSUSE-Leap-16*"]
  }

  filter {
    name   = "architecture"
    values = [local.arch]
  }

  filter {
    name   = "state"
    values = ["available"]
  }
}

resource "aws_security_group" "jumphost" {
  name        = "${var.cluster_name}-build"
  description = "Image build host: egress only"
  vpc_id      = local.infra.vpc_id
}

resource "aws_vpc_security_group_egress_rule" "jumphost" {
  security_group_id = aws_security_group.jumphost.id
  cidr_ipv4         = "0.0.0.0/0"
  ip_protocol       = "-1"
}

resource "aws_instance" "jumphost" {
  ami           = local.jumphost_ami_id
  instance_type = local.jumphost_instance_type

  subnet_id                   = local.infra.public_subnet_ids[0]
  associate_public_ip_address = true
  vpc_security_group_ids      = [aws_security_group.jumphost.id]
  iam_instance_profile        = aws_iam_instance_profile.jumphost.name

  user_data_base64 = local.user_data
  # A new configuration is a new build host and a new build.
  user_data_replace_on_change = true
  # The script powers the host off after the upload: stopped, not terminated, so Terraform
  # does not recreate it.
  instance_initiated_shutdown_behavior = "stop"

  root_block_device {
    volume_size = 100
    volume_type = "gp3"
    encrypted   = true
  }

  metadata_options {
    http_tokens   = "required"
    http_endpoint = "enabled"
  }

  tags = {
    Name              = "${var.cluster_name}-build"
    "elemental-role"  = "builder"
    "elemental-build" = local.build_id
  }

  # The upload starts minutes after boot and needs the policy.
  depends_on = [aws_iam_role_policy.jumphost]

  lifecycle {
    precondition {
      condition     = local.user_data_bytes <= 16384
      error_message = "The build host's user_data is ${nonsensitive(local.user_data_bytes)} bytes gzipped, over EC2's 16384-byte limit: the configuration directory is too large to send inline."
    }
  }
}

# elemental3-deploy waits for the raw image between two applies (see WaitForBuild): the first
# creates the build host; the second, with ready_build set to this build, imports the image.
locals {
  ready = var.ready_build == local.build_id
}

moved {
  from = aws_ebs_snapshot_import.image
  to   = aws_ebs_snapshot_import.image[0]
}

moved {
  from = aws_ami.image
  to   = aws_ami.image[0]
}

resource "aws_ebs_snapshot_import" "image" {
  count = local.ready ? 1 : 0

  role_name = aws_iam_role.vmimport.name

  disk_container {
    format = "RAW"

    user_bucket {
      s3_bucket = aws_s3_bucket.build.id
      s3_key    = local.raw_key
    }
  }

  depends_on = [aws_iam_role_policy.vmimport]

  timeouts {
    create = "60m"
  }

  tags = {
    Name              = local.ami_name
    "elemental-role"  = "image"
    "elemental-build" = local.build_id
  }

  # VM Import sets its own description, and the attribute forces replacement: without this,
  # every later plan would replace the snapshot, the AMI and the nodes.
  lifecycle {
    ignore_changes = [description]
  }
}

resource "aws_ami" "image" {
  count = local.ready ? 1 : 0

  name                = local.ami_name
  architecture        = local.arch
  virtualization_type = "hvm"
  ena_support         = true

  # The raw image has an EFI system partition only.
  boot_mode    = "uefi"
  imds_support = "v2.0"

  root_device_name = "/dev/xvda"

  ebs_block_device {
    device_name           = "/dev/xvda"
    snapshot_id           = aws_ebs_snapshot_import.image[0].id
    volume_size           = aws_ebs_snapshot_import.image[0].volume_size
    volume_type           = "gp3"
    delete_on_termination = true
  }

  tags = {
    Name              = local.ami_name
    "elemental-role"  = "image"
    "elemental-build" = local.build_id
  }
}
