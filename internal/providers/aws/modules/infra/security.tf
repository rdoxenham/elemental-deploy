# Load balancers filter clients; nodes accept load balancer traffic by security group.

resource "aws_security_group" "api_lb" {
  name        = "${var.cluster_name}-api-lb"
  description = "Internal Kubernetes API load balancer"
  vpc_id      = aws_vpc.this.id
}

resource "aws_vpc_security_group_ingress_rule" "api_lb" {
  for_each = toset(["6443", "9345"])

  security_group_id = aws_security_group.api_lb.id
  cidr_ipv4         = var.vpc_cidr
  ip_protocol       = "tcp"
  from_port         = tonumber(each.value)
  to_port           = tonumber(each.value)
}

resource "aws_vpc_security_group_egress_rule" "api_lb" {
  security_group_id = aws_security_group.api_lb.id
  cidr_ipv4         = var.vpc_cidr
  ip_protocol       = "-1"
}

resource "aws_security_group" "public_lb" {
  name        = "${var.cluster_name}-public-lb"
  description = "Public ingress and Kubernetes API load balancer"
  vpc_id      = aws_vpc.this.id
}

locals {
  public_rules = merge(
    { for c in var.api_cidrs : "6443/${c}" => { port = 6443, cidr = c } },
    { for p in setproduct(["80", "443"], var.ingress_cidrs) : "${p[0]}/${p[1]}" => { port = tonumber(p[0]), cidr = p[1] } },
  )
}

resource "aws_vpc_security_group_ingress_rule" "public_lb" {
  for_each = local.public_rules

  security_group_id = aws_security_group.public_lb.id
  cidr_ipv4         = each.value.cidr
  ip_protocol       = "tcp"
  from_port         = each.value.port
  to_port           = each.value.port
}

resource "aws_vpc_security_group_egress_rule" "public_lb" {
  security_group_id = aws_security_group.public_lb.id
  cidr_ipv4         = var.vpc_cidr
  ip_protocol       = "-1"
}

resource "aws_security_group" "nodes" {
  name        = "${var.cluster_name}-nodes"
  description = "Cluster nodes"
  vpc_id      = aws_vpc.this.id
}

resource "aws_vpc_security_group_ingress_rule" "nodes_self" {
  security_group_id            = aws_security_group.nodes.id
  referenced_security_group_id = aws_security_group.nodes.id
  ip_protocol                  = "-1"
}

resource "aws_vpc_security_group_ingress_rule" "nodes_from_lb" {
  for_each = local.target_groups

  security_group_id            = aws_security_group.nodes.id
  referenced_security_group_id = each.value.lb == "api" ? aws_security_group.api_lb.id : aws_security_group.public_lb.id
  ip_protocol                  = "tcp"
  from_port                    = each.value.port
  to_port                      = each.value.port
}

resource "aws_vpc_security_group_ingress_rule" "nodes_ingress_health" {
  security_group_id            = aws_security_group.nodes.id
  referenced_security_group_id = aws_security_group.public_lb.id
  ip_protocol                  = "tcp"
  from_port                    = 8080
  to_port                      = 8080
}

resource "aws_vpc_security_group_egress_rule" "nodes" {
  security_group_id = aws_security_group.nodes.id
  cidr_ipv4         = "0.0.0.0/0"
  ip_protocol       = "-1"
}
