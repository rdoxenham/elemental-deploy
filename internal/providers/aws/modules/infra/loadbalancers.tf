# Two Network Load Balancers:
#   api:    internal, static address = network.apiVIP; nodes join (9345) and reach the
#           Kubernetes API (6443) through it.
#   public: internet-facing; kubectl (6443) from api_cidrs, ingress (80, 443) from
#           ingress_cidrs.
# Every target group points at the control-plane nodes (registered by the nodes module).
# preserve_client_ip = false: control-plane nodes dial the load balancer they are
# targets of, and client IP preservation makes that connection hairpin and drop.

#
# The supervisor port (9345) only listens once a node has joined; checking it would stall
# the join, so it is checked on 6443. Ingress (80, 443) goes to Traefik on the control
# planes with PROXY protocol (configured by elemental3-deploy, see traefik.yaml.tmpl);
# the checker sends no PROXY header, so Traefik's /ping entrypoint (8080) is checked.
locals {
  target_groups = {
    api-6443    = { lb = "api", port = 6443, health_port = 6443, proxy_protocol = false }
    api-9345    = { lb = "api", port = 9345, health_port = 6443, proxy_protocol = false }
    public-6443 = { lb = "public", port = 6443, health_port = 6443, proxy_protocol = false }
    public-80   = { lb = "public", port = 80, health_port = 8080, proxy_protocol = true }
    public-443  = { lb = "public", port = 443, health_port = 8080, proxy_protocol = true }
  }
}

resource "aws_lb" "api" {
  name               = "${var.cluster_name}-api"
  internal           = true
  load_balancer_type = "network"
  security_groups    = [aws_security_group.api_lb.id]

  enable_cross_zone_load_balancing = true

  # The first zone gets the static apiVIP, the others an automatic address.
  dynamic "subnet_mapping" {
    for_each = aws_subnet.private

    content {
      subnet_id            = subnet_mapping.value.id
      private_ipv4_address = subnet_mapping.key == 0 ? local.api_vip : null
    }
  }
}

# With network.hostnames: sslip, an Elastic IP per zone: static addresses, so that services
# behind the ingress can be named <service>-<address>.sslip.io. Switching replaces the load
# balancer.
resource "aws_eip" "public_lb" {
  count = var.public_eips ? length(local.zones) : 0

  domain = "vpc"

  tags = { Name = "${var.cluster_name}-public-${local.zones[count.index]}" }
}

resource "aws_lb" "public" {
  name               = "${var.cluster_name}-public"
  internal           = false
  load_balancer_type = "network"
  security_groups    = [aws_security_group.public_lb.id]

  dynamic "subnet_mapping" {
    for_each = aws_subnet.public

    content {
      subnet_id     = subnet_mapping.value.id
      allocation_id = var.public_eips ? aws_eip.public_lb[subnet_mapping.key].id : null
    }
  }

  enable_cross_zone_load_balancing = true

  depends_on = [aws_route_table_association.public]
}

resource "aws_lb_target_group" "this" {
  for_each = local.target_groups

  name        = "${var.cluster_name}-${each.key}"
  port        = each.value.port
  protocol    = "TCP"
  target_type = "ip"
  vpc_id      = aws_vpc.this.id

  preserve_client_ip = false
  proxy_protocol_v2  = each.value.proxy_protocol

  health_check {
    protocol = "TCP"
    port     = tostring(each.value.health_port)
  }
}

resource "aws_lb_listener" "this" {
  for_each = local.target_groups

  load_balancer_arn = each.value.lb == "api" ? aws_lb.api.arn : aws_lb.public.arn
  port              = each.value.port
  protocol          = "TCP"

  default_action {
    type             = "forward"
    target_group_arn = aws_lb_target_group.this[each.key].arn
  }
}
