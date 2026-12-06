data "aws_availability_zones" "available" {
  state = "available"

  filter {
    name   = "opt-in-status"
    values = ["opt-in-not-required"]
  }
}

locals {
  tags = merge(var.tags, {
    "elemental-cluster"    = var.cluster_name
    "elemental-managed-by" = "elemental-deploy"
  })

  zones = length(var.zones) > 0 ? var.zones : slice(data.aws_availability_zones.available.names, 0, var.zone_count)

  # Low half of the VPC: public subnets (load balancer, NAT). High half: private subnets
  # (nodes, internal load balancer). Each half is split into one subnet per zone.
  zone_bits            = length(local.zones) <= 1 ? 0 : ceil(log(length(local.zones), 2))
  public_subnet_cidrs  = [for i in range(length(local.zones)) : cidrsubnet(cidrsubnet(var.vpc_cidr, 1, 0), local.zone_bits, i)]
  private_subnet_cidrs = [for i in range(length(local.zones)) : cidrsubnet(cidrsubnet(var.vpc_cidr, 1, 1), local.zone_bits, i)]

  # Host 10 of the first private subnet: the internal load balancer's static address, which
  # Elemental needs as an IP (network.apiVIP) to write the nodes' join URL.
  api_vip = cidrhost(local.private_subnet_cidrs[0], 10)
}

resource "aws_vpc" "this" {
  cidr_block           = var.vpc_cidr
  enable_dns_support   = true
  enable_dns_hostnames = true

  tags = { Name = var.cluster_name }
}

resource "aws_subnet" "public" {
  count = length(local.zones)

  vpc_id            = aws_vpc.this.id
  cidr_block        = local.public_subnet_cidrs[count.index]
  availability_zone = local.zones[count.index]

  tags = { Name = "${var.cluster_name}-public-${local.zones[count.index]}" }
}

resource "aws_subnet" "private" {
  count = length(local.zones)

  vpc_id            = aws_vpc.this.id
  cidr_block        = local.private_subnet_cidrs[count.index]
  availability_zone = local.zones[count.index]

  tags = { Name = "${var.cluster_name}-private-${local.zones[count.index]}" }
}

resource "aws_internet_gateway" "this" {
  vpc_id = aws_vpc.this.id

  tags = { Name = var.cluster_name }
}

resource "aws_route_table" "public" {
  vpc_id = aws_vpc.this.id

  route {
    cidr_block = "0.0.0.0/0"
    gateway_id = aws_internet_gateway.this.id
  }

  tags = { Name = "${var.cluster_name}-public" }
}

resource "aws_route_table_association" "public" {
  count = length(local.zones)

  subnet_id      = aws_subnet.public[count.index].id
  route_table_id = aws_route_table.public.id
}

# One NAT gateway for egress (images, charts): nodes have no public address.
resource "aws_eip" "nat" {
  domain = "vpc"

  tags = { Name = "${var.cluster_name}-nat" }
}

resource "aws_nat_gateway" "this" {
  allocation_id = aws_eip.nat.id
  subnet_id     = aws_subnet.public[0].id

  depends_on = [aws_internet_gateway.this]

  tags = { Name = var.cluster_name }
}

resource "aws_route_table" "private" {
  vpc_id = aws_vpc.this.id

  route {
    cidr_block     = "0.0.0.0/0"
    nat_gateway_id = aws_nat_gateway.this.id
  }

  tags = { Name = "${var.cluster_name}-private" }
}

resource "aws_route_table_association" "private" {
  count = length(local.zones)

  subnet_id      = aws_subnet.private[count.index].id
  route_table_id = aws_route_table.private.id
}

data "aws_ec2_instance_type" "control_plane" {
  instance_type = var.control_plane_instance_type
}
