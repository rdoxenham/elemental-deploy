locals {
  nodes          = { for n in var.nodes : n.hostname => n }
  control_planes = { for h, n in local.nodes : h => n if n.type == "server" }

  # Every control-plane node is a target of every target group.
  targets = merge([
    for tg, v in local.infra.target_groups : {
      for h in keys(local.control_planes) : "${tg}/${h}" => { arn = v.arn, port = v.port, hostname = h }
    }
  ]...)
}

locals {
  # Whether the nodes fetch the configuration is not secret, the configuration is.
  remote_config = nonsensitive(var.cluster_config != null)
}

# Uploaded when the configuration does not fit the user data; the user data then points at it
# (s3:// URL and SHA-512), and the nodes get the profile that may read it.
resource "aws_s3_object" "cluster_config" {
  count = local.remote_config ? 1 : 0

  bucket                 = local.infra.config_bucket
  key                    = "cluster.ign"
  content                = var.cluster_config
  content_type           = "application/json"
  server_side_encryption = "AES256"
}

resource "aws_instance" "node" {
  for_each = local.nodes

  ami                    = local.ami[each.value.instance_type]
  instance_type          = each.value.instance_type
  subnet_id              = local.infra.private_subnet_ids[each.value.zone % length(local.infra.private_subnet_ids)]
  vpc_security_group_ids = [local.infra.node_security_group_id]
  iam_instance_profile   = local.remote_config ? local.infra.node_instance_profile : null
  user_data_base64       = lookup(var.user_data, each.key, null)

  metadata_options {
    http_tokens = "required"
  }

  root_block_device {
    volume_size           = each.value.disk_size_gb
    volume_type           = "gp3"
    encrypted             = true
    delete_on_termination = true
  }

  tags = merge(var.tags, {
    Name             = each.key
    "elemental-pool" = each.value.pool
    "elemental-role" = each.value.type
  })

  # The configuration a node fetches at first boot must be uploaded first.
  depends_on = [aws_s3_object.cluster_config]

  # Ignition only runs on first boot: a re-render (or a newer image) must not replace
  # running nodes. Upgrades are Elemental's job.
  lifecycle {
    ignore_changes = [user_data_base64, ami]

    precondition {
      condition     = contains(keys(var.user_data), each.key)
      error_message = "No rendered configuration for ${each.key}."
    }

    precondition {
      condition     = local.ami[each.value.instance_type] != null
      error_message = "No ${local.arch[each.value.instance_type]} image matches image.name for ${each.value.instance_type}."
    }
  }
}

resource "aws_lb_target_group_attachment" "control_plane" {
  for_each = local.targets

  target_group_arn = each.value.arn
  target_id        = aws_instance.node[each.value.hostname].private_ip
  port             = each.value.port
}
