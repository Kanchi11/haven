# A VPC across two zones. Public subnets hold the machines (with public
# addresses, so no NAT gateway to pay for) and the public load balancer;
# private subnets hold the database and the internal load balancer.

data "aws_availability_zones" "up" {
  state = "available"
}

locals {
  zones = slice(data.aws_availability_zones.up.names, 0, 2)
}

resource "aws_vpc" "main" {
  cidr_block           = "10.40.0.0/16"
  enable_dns_hostnames = true
  tags                 = { Name = "haven-ha" }
}

resource "aws_internet_gateway" "main" {
  vpc_id = aws_vpc.main.id
}

resource "aws_subnet" "public" {
  count                   = 2
  vpc_id                  = aws_vpc.main.id
  availability_zone       = local.zones[count.index]
  cidr_block              = cidrsubnet(aws_vpc.main.cidr_block, 8, count.index)
  map_public_ip_on_launch = true
  tags                    = { Name = "haven-ha-public-${count.index}" }
}

resource "aws_subnet" "private" {
  count             = 2
  vpc_id            = aws_vpc.main.id
  availability_zone = local.zones[count.index]
  cidr_block        = cidrsubnet(aws_vpc.main.cidr_block, 8, 10 + count.index)
  tags              = { Name = "haven-ha-private-${count.index}" }
}

resource "aws_route_table" "public" {
  vpc_id = aws_vpc.main.id
  route {
    cidr_block = "0.0.0.0/0"
    gateway_id = aws_internet_gateway.main.id
  }
}

resource "aws_route_table_association" "public" {
  count          = 2
  subnet_id      = aws_subnet.public[count.index].id
  route_table_id = aws_route_table.public.id
}

# ---- security groups: each tier accepts only the tier in front of it

resource "aws_security_group" "edge" {
  name        = "haven-ha-edge"
  description = "Public load balancer"
  vpc_id      = aws_vpc.main.id
  ingress {
    description = "HTTP from the allowed addresses"
    from_port   = 80
    to_port     = 80
    protocol    = "tcp"
    cidr_blocks = [var.allowed_cidr]
  }
  lifecycle {
    precondition {
      condition     = !var.dev_login || endswith(var.allowed_cidr, "/32")
      error_message = "dev_login lets anyone who reaches the load balancer sign in as anyone: set allowed_cidr to your own address/32."
    }
  }
  egress {
    from_port   = 0
    to_port     = 0
    protocol    = "-1"
    cidr_blocks = [aws_vpc.main.cidr_block]
  }
}

resource "aws_security_group" "node" {
  name        = "haven-ha-node"
  description = "Haven machines"
  vpc_id      = aws_vpc.main.id
  egress {
    description = "Package installs, image pulls, AWS APIs"
    from_port   = 0
    to_port     = 0
    protocol    = "-1"
    cidr_blocks = ["0.0.0.0/0"]
  }
}

resource "aws_vpc_security_group_ingress_rule" "node_from_edge" {
  security_group_id            = aws_security_group.node.id
  referenced_security_group_id = aws_security_group.edge.id
  ip_protocol                  = "tcp"
  from_port                    = 8080
  to_port                      = 8081
  description                  = "Router traffic and health checks"
}

resource "aws_vpc_security_group_ingress_rule" "node_from_node" {
  security_group_id            = aws_security_group.node.id
  referenced_security_group_id = aws_security_group.node.id
  ip_protocol                  = "tcp"
  from_port                    = 1024
  to_port                      = 65535
  description                  = "Routers reach app copies on other machines"
}

resource "aws_vpc_security_group_ingress_rule" "node_from_cp_lb" {
  security_group_id            = aws_security_group.node.id
  referenced_security_group_id = aws_security_group.cp_lb.id
  ip_protocol                  = "tcp"
  from_port                    = 8090
  to_port                      = 8090
  description                  = "Control plane API through the internal load balancer"
}

resource "aws_security_group" "cp_lb" {
  name        = "haven-ha-cp-lb"
  description = "Internal load balancer in front of the control planes"
  vpc_id      = aws_vpc.main.id
  ingress {
    description     = "Routers and agents"
    from_port       = 8090
    to_port         = 8090
    protocol        = "tcp"
    security_groups = [aws_security_group.node.id]
  }
  egress {
    from_port   = 0
    to_port     = 0
    protocol    = "-1"
    cidr_blocks = [aws_vpc.main.cidr_block]
  }
}

resource "aws_security_group" "db" {
  name        = "haven-ha-db"
  description = "Postgres, for the control planes only"
  vpc_id      = aws_vpc.main.id
  ingress {
    description     = "Control planes"
    from_port       = 5432
    to_port         = 5432
    protocol        = "tcp"
    security_groups = [aws_security_group.node.id]
  }
}
