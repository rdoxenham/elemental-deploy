# A custom-mode VPC with one regional subnet for the nodes, and Cloud NAT on a reserved
# address for their egress (images, charts): nodes have no public address.

data "google_compute_zones" "available" {
  region = var.region
  status = "UP"
}

locals {
  labels = merge(var.labels, {
    "elemental-cluster"    = var.cluster_name
    "elemental-managed-by" = "elemental-deploy"
  })

  zones = length(var.zones) > 0 ? var.zones : slice(sort(data.google_compute_zones.available.names), 0, min(var.zone_count, length(data.google_compute_zones.available.names)))

  # Host 10 of the subnet: the internal load balancer's reserved address, which Elemental
  # needs as an IP (network.apiVIP) to write the nodes' join URL.
  api_vip = cidrhost(var.vpc_cidr, 10)

  # Network tags the firewall rules select nodes by.
  tags = {
    control_plane = "${var.cluster_name}-control-plane"
    agent         = "${var.cluster_name}-agent"
  }
}

# MTU 1500: what RKE2's canal (VXLAN) is set up for by default. Google's default for custom
# networks is 1460, which would need the pod MTU lowered.
resource "google_compute_network" "this" {
  name                    = var.cluster_name
  description             = "elemental-deploy cluster ${var.cluster_name}"
  auto_create_subnetworks = false
  routing_mode            = "REGIONAL"
  mtu                     = 1500
}

resource "google_compute_subnetwork" "this" {
  name          = var.cluster_name
  network       = google_compute_network.this.id
  region        = var.region
  ip_cidr_range = var.vpc_cidr
}

# Reserved, so the egress address survives a replaced NAT: the firewall admits it to the
# external load balancer (nodes reach Rancher, for example, through it).
resource "google_compute_address" "nat" {
  name         = "${var.cluster_name}-nat"
  region       = var.region
  address_type = "EXTERNAL"
  labels       = local.labels
}

resource "google_compute_router" "this" {
  name    = var.cluster_name
  network = google_compute_network.this.id
  region  = var.region
}

resource "google_compute_router_nat" "this" {
  name                               = var.cluster_name
  router                             = google_compute_router.this.name
  region                             = var.region
  nat_ip_allocate_option             = "MANUAL_ONLY"
  nat_ips                            = [google_compute_address.nat.self_link]
  source_subnetwork_ip_ranges_to_nat = "ALL_SUBNETWORKS_ALL_IP_RANGES"
}
