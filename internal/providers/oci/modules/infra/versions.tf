terraform {
  required_version = ">= 1.6.0"

  required_providers {
    oci = {
      source  = "oracle/oci"
      version = ">= 6.0, < 10.0"
    }
  }
}

# Credentials from ~/.oci/config (profile: cloud.profile, default DEFAULT): an API key, or a
# session token (oci session authenticate; elemental3-deploy sets auth from the profile).
provider "oci" {
  region              = var.region
  config_file_profile = var.profile
  auth                = var.auth
}
