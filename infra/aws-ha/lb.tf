# Two load balancers. The public one spreads app traffic over every
# machine's router. The internal one finds the control-plane leader for
# routers and agents: only the leader listens on 8090, so only the leader
# passes the health check.

resource "aws_lb" "edge" {
  name                       = "haven-ha-edge"
  load_balancer_type         = "application"
  security_groups            = [aws_security_group.edge.id]
  subnets                    = aws_subnet.public[*].id
  idle_timeout               = 120
  drop_invalid_header_fields = true
}

resource "aws_lb_target_group" "router" {
  name                 = "haven-ha-router"
  port                 = 8080
  protocol             = "HTTP"
  vpc_id               = aws_vpc.main.id
  deregistration_delay = 15
  health_check {
    path                = "/healthz"
    port                = "8081"
    interval            = 10
    healthy_threshold   = 2
    unhealthy_threshold = 2
  }
}

resource "aws_lb_listener" "http" {
  load_balancer_arn = aws_lb.edge.arn
  port              = 80
  protocol          = "HTTP"
  default_action {
    type             = "forward"
    target_group_arn = aws_lb_target_group.router.arn
  }
}

resource "aws_lb" "cp" {
  name               = "haven-ha-cp"
  internal           = true
  load_balancer_type = "application"
  security_groups    = [aws_security_group.cp_lb.id]
  subnets            = aws_subnet.public[*].id
  idle_timeout       = 300 # routers and agents hold long polls open
}

resource "aws_lb_target_group" "cp" {
  name                 = "haven-ha-cp"
  port                 = 8090
  protocol             = "HTTP"
  vpc_id               = aws_vpc.main.id
  deregistration_delay = 5
  health_check {
    path                = "/healthz"
    interval            = 5
    timeout             = 2
    healthy_threshold   = 2
    unhealthy_threshold = 2
  }
}

resource "aws_lb_listener" "cp" {
  load_balancer_arn = aws_lb.cp.arn
  port              = 8090
  protocol          = "HTTP"
  default_action {
    type             = "forward"
    target_group_arn = aws_lb_target_group.cp.arn
  }
}
