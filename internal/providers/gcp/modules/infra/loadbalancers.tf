# Two regional passthrough Network Load Balancers over the control planes:
#   internal: 6443 and 9345 on host 10 of the subnet (network.apiVIP); nodes join and reach
#             the Kubernetes API through it.
#   external: 6443 (api_cidrs), 80 and 443 (ingress_cidrs) on a reserved public address.
# Passthrough load balancers keep the client address and deliver packets with their own
# address as destination: control planes route both addresses locally (elemental3-deploy adds
# the routes to their configuration). Backends are one unmanaged instance group per zone,
# filled with the control planes by the nodes module.
#
# Ingress goes to Traefik on the control planes (configured by elemental3-deploy, see
# traefik.yaml.tmpl), health-checked on its /ping entrypoint (8080).

resource "google_compute_address" "internal" {
  name         = "${var.cluster_name}-api"
  region       = var.region
  address_type = "INTERNAL"
  purpose      = "SHARED_LOADBALANCER_VIP"
  subnetwork   = google_compute_subnetwork.this.id
  address      = local.api_vip
  labels       = local.labels
}

resource "google_compute_address" "external" {
  name         = "${var.cluster_name}-public"
  region       = var.region
  address_type = "EXTERNAL"
  labels       = local.labels
}

locals {
  listeners = {
    int-6443 = { scheme = "INTERNAL", port = 6443, health = { type = "tcp", port = 6443 } }
    # The supervisor port only listens once a node has joined: checked on 6443.
    int-9345 = { scheme = "INTERNAL", port = 9345, health = { type = "tcp", port = 6443 } }
    ext-6443 = { scheme = "EXTERNAL", port = 6443, health = { type = "tcp", port = 6443 } }
    ext-80   = { scheme = "EXTERNAL", port = 80, health = { type = "http", port = 8080 } }
    ext-443  = { scheme = "EXTERNAL", port = 443, health = { type = "http", port = 8080 } }
  }
}

resource "google_compute_instance_group" "control_plane" {
  for_each = toset(local.zones)

  name    = "${var.cluster_name}-cp-${each.key}"
  zone    = each.key
  network = google_compute_network.this.id

  # Members are google_compute_instance_group_membership resources of the nodes module.
  lifecycle {
    ignore_changes = [instances]
  }
}

resource "google_compute_region_health_check" "this" {
  for_each = local.listeners

  name                = "${var.cluster_name}-${each.key}"
  region              = var.region
  check_interval_sec  = 10
  timeout_sec         = 5
  healthy_threshold   = 2
  unhealthy_threshold = 2

  dynamic "tcp_health_check" {
    for_each = each.value.health.type == "tcp" ? [1] : []

    content {
      port = each.value.health.port
    }
  }

  dynamic "http_health_check" {
    for_each = each.value.health.type == "http" ? [1] : []

    content {
      port         = each.value.health.port
      request_path = "/ping"
    }
  }
}

resource "google_compute_region_backend_service" "this" {
  for_each = local.listeners

  name                  = "${var.cluster_name}-${each.key}"
  region                = var.region
  load_balancing_scheme = each.value.scheme
  protocol              = "TCP"
  network               = each.value.scheme == "INTERNAL" ? google_compute_network.this.id : null
  health_checks         = [google_compute_region_health_check.this[each.key].id]
  # The 300 s default delays every membership removal.
  connection_draining_timeout_sec = 0

  dynamic "backend" {
    for_each = google_compute_instance_group.control_plane

    content {
      group          = backend.value.self_link
      balancing_mode = "CONNECTION"
    }
  }
}

resource "google_compute_forwarding_rule" "this" {
  for_each = local.listeners

  name                  = "${var.cluster_name}-${each.key}"
  region                = var.region
  load_balancing_scheme = each.value.scheme
  ip_protocol           = "TCP"
  ports                 = [tostring(each.value.port)]
  ip_address            = each.value.scheme == "INTERNAL" ? google_compute_address.internal.address : google_compute_address.external.address
  backend_service       = google_compute_region_backend_service.this[each.key].id
  network               = each.value.scheme == "INTERNAL" ? google_compute_network.this.id : null
  subnetwork            = each.value.scheme == "INTERNAL" ? google_compute_subnetwork.this.id : null
  labels                = local.labels
}
