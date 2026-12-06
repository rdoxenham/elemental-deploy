# Holds only the raw image the build host uploads (images/), which the snapshot import
# reads. Nodes read nothing from it.

resource "random_id" "bucket_suffix" {
  byte_length = 4
}

resource "aws_s3_bucket" "build" {
  bucket = "${var.cluster_name}-build-${random_id.bucket_suffix.hex}"

  # Destroy must not be blocked by leftovers.
  force_destroy = true
}

resource "aws_s3_bucket_public_access_block" "build" {
  bucket = aws_s3_bucket.build.id

  block_public_acls       = true
  block_public_policy     = true
  ignore_public_acls      = true
  restrict_public_buckets = true
}

# SSE-S3: SSE-KMS would need extra grants for the vmimport role.
resource "aws_s3_bucket_server_side_encryption_configuration" "build" {
  bucket = aws_s3_bucket.build.id

  rule {
    apply_server_side_encryption_by_default {
      sse_algorithm = "AES256"
    }
  }
}

resource "aws_s3_bucket_ownership_controls" "build" {
  bucket = aws_s3_bucket.build.id

  rule {
    object_ownership = "BucketOwnerEnforced"
  }
}

# The raw image is only needed for the import: expired after a day.
resource "aws_s3_bucket_lifecycle_configuration" "build" {
  bucket = aws_s3_bucket.build.id

  rule {
    id     = "expire-raw-images"
    status = "Enabled"

    filter {
      prefix = "images/"
    }

    expiration {
      days = 1
    }
  }
}
