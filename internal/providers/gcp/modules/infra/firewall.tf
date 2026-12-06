# Firewall rules by network tag. Passthrough load balancers keep the client address, so the
# rules name the clients themselves: api_cidrs and ingress_cidrs, and the nodes' own NAT
# address (agents reach services behind the ingress, e.g. Rancher, through it).

locals {
  # Probe sources of passthrough load balancers.
  # https://cloud.google.com/load-balancing/docs/health-check-concepts#ip-ranges
  health_check_ranges = ["35.191.0.0/16", "130.211.0.0/22", "209.85.152.0/22", "209.85.204.0/22"]

  nat_cidr = "${google_compute_address.nat.address}/32"
}

resource "google_compute_firewall" "nodes" {
  name        = "${var.cluster_name}-nodes"
  description = "Everything between cluster nodes"
  network     = google_compute_network.this.id
  source_tags = values(local.tags)
  target_tags = values(local.tags)

  allow {
    protocol = "all"
  }
}

resource "google_compute_firewall" "api" {
  name          = "${var.cluster_name}-api"
  description   = "Kubernetes API through the external load balancer"
  network       = google_compute_network.this.id
  source_ranges = concat(var.api_cidrs, [local.nat_cidr])
  target_tags   = [local.tags.control_plane]

  allow {
    protocol = "tcp"
    ports    = ["6443"]
  }
}

resource "google_compute_firewall" "ingress" {
  name          = "${var.cluster_name}-ingress"
  description   = "Ingress through the external load balancer"
  network       = google_compute_network.this.id
  source_ranges = concat(var.ingress_cidrs, [local.nat_cidr])
  target_tags   = [local.tags.control_plane]

  allow {
    protocol = "tcp"
    ports    = ["80", "443"]
  }
}

resource "google_compute_firewall" "health" {
  name          = "${var.cluster_name}-health"
  description   = "Load balancer health checks"
  network       = google_compute_network.this.id
  source_ranges = local.health_check_ranges
  target_tags   = [local.tags.control_plane]

  allow {
    protocol = "tcp"
    ports    = ["6443", "8080"]
  }
}
