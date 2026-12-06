# Each instance type runs the image of its architecture, so pools can mix x86_64 and arm64.

data "aws_ec2_instance_type" "this" {
  for_each = toset([for n in var.nodes : n.instance_type])

  instance_type = each.value
}

locals {
  arch = {
    for t, d in data.aws_ec2_instance_type.this :
    t => contains(d.supported_architectures, "arm64") ? "arm64" : "x86_64"
  }
}

data "aws_ami" "this" {
  for_each = var.image.id == null ? toset(values(local.arch)) : toset([])

  owners      = [var.image.owner]
  most_recent = true

  filter {
    name   = "name"
    values = [var.image.name]
  }

  filter {
    name   = "architecture"
    values = [each.value]
  }
}

locals {
  ami = {
    for t, a in local.arch : t => var.image.id != null ? var.image.id : try(data.aws_ami.this[a].id, null)
  }
}
