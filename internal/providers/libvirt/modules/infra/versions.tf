terraform {
  required_version = ">= 1.6.0"

  required_providers {
    libvirt = {
      source = "dmacvicar/libvirt"
      # 0.9 is a rewrite with a different schema.
      version = ">= 0.8.3, < 0.9.0"
    }
  }
}

provider "libvirt" {
  uri = var.libvirt_uri
}
