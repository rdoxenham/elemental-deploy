# Two roles, scoped to this cluster's bucket where AWS allows it. Nodes get no instance
# profile: they call no AWS API.

# --- vmimport: assumed by the snapshot import service to read the raw image ---

data "aws_iam_policy_document" "vmimport_trust" {
  statement {
    effect  = "Allow"
    actions = ["sts:AssumeRole"]

    principals {
      type        = "Service"
      identifiers = ["vmie.amazonaws.com"]
    }

    # The import service always presents the external ID "vmimport".
    condition {
      test     = "StringEquals"
      variable = "sts:ExternalId"
      values   = ["vmimport"]
    }
  }
}

resource "aws_iam_role" "vmimport" {
  name               = "${var.cluster_name}-vmimport"
  assume_role_policy = data.aws_iam_policy_document.vmimport_trust.json
}

data "aws_iam_policy_document" "vmimport" {
  statement {
    actions   = ["s3:GetBucketLocation", "s3:ListBucket"]
    resources = [aws_s3_bucket.build.arn]
  }

  statement {
    actions   = ["s3:GetObject"]
    resources = ["${aws_s3_bucket.build.arn}/images/*"]
  }

  # The import's EC2 operations act on objects that do not exist yet or take no ARN.
  statement {
    actions   = ["ec2:ModifySnapshotAttribute", "ec2:CopySnapshot", "ec2:RegisterImage", "ec2:Describe*"]
    resources = ["*"]
  }
}

resource "aws_iam_role_policy" "vmimport" {
  name   = "${var.cluster_name}-vmimport"
  role   = aws_iam_role.vmimport.id
  policy = data.aws_iam_policy_document.vmimport.json
}

# --- build host: uploads the raw image, nothing else ---

data "aws_iam_policy_document" "jumphost_trust" {
  statement {
    effect  = "Allow"
    actions = ["sts:AssumeRole"]

    principals {
      type        = "Service"
      identifiers = ["ec2.amazonaws.com"]
    }
  }
}

resource "aws_iam_role" "jumphost" {
  name               = "${var.cluster_name}-build"
  assume_role_policy = data.aws_iam_policy_document.jumphost_trust.json
}

data "aws_iam_policy_document" "jumphost" {
  # LIST rather than HEAD for the existence check: a HEAD on a missing key returns 403 under
  # a prefix condition.
  statement {
    actions   = ["s3:ListBucket"]
    resources = [aws_s3_bucket.build.arn]

    condition {
      test     = "StringLike"
      variable = "s3:prefix"
      values   = ["images/*"]
    }
  }

  # No s3:DeleteObject: the lifecycle rule expires the raw image.
  statement {
    actions   = ["s3:PutObject", "s3:AbortMultipartUpload"]
    resources = ["${aws_s3_bucket.build.arn}/images/*"]
  }
}

resource "aws_iam_role_policy" "jumphost" {
  name   = "${var.cluster_name}-build"
  role   = aws_iam_role.jumphost.id
  policy = data.aws_iam_policy_document.jumphost.json
}

resource "aws_iam_instance_profile" "jumphost" {
  name = "${var.cluster_name}-build"
  role = aws_iam_role.jumphost.name
}
