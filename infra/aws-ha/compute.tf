data "aws_ssm_parameter" "ubuntu" {
  name = "/aws/service/canonical/ubuntu/server/24.04/stable/current/arm64/hvm/ebs-gp3/ami-id"
}

data "aws_iam_policy_document" "assume_ec2" {
  statement {
    actions = ["sts:AssumeRole"]
    principals {
      type        = "Service"
      identifiers = ["ec2.amazonaws.com"]
    }
  }
}

resource "aws_iam_role" "node" {
  name               = "haven-ha-node"
  assume_role_policy = data.aws_iam_policy_document.assume_ec2.json
}

resource "aws_iam_role_policy_attachment" "ssm" {
  role       = aws_iam_role.node.name
  policy_arn = "arn:aws:iam::aws:policy/AmazonSSMManagedInstanceCore"
}

data "aws_iam_policy_document" "node" {
  statement {
    sid       = "Releases"
    actions   = ["s3:GetObject"]
    resources = ["arn:aws:s3:::${var.release_bucket}/releases/*"]
  }
  statement {
    sid       = "Keys"
    actions   = ["ssm:GetParameter"]
    resources = [aws_ssm_parameter.keys.arn, aws_ssm_parameter.db_url.arn]
  }
  statement {
    sid       = "Images"
    actions   = ["ecr:GetAuthorizationToken", "ecr:BatchGetImage", "ecr:GetDownloadUrlForLayer"]
    resources = ["*"]
  }
}

resource "aws_iam_role_policy" "node" {
  role   = aws_iam_role.node.id
  policy = data.aws_iam_policy_document.node.json
}

resource "aws_iam_instance_profile" "node" {
  name = "haven-ha-node"
  role = aws_iam_role.node.name
}

resource "aws_launch_template" "node" {
  name_prefix            = "haven-ha-"
  image_id               = data.aws_ssm_parameter.ubuntu.value
  instance_type          = var.instance_type
  vpc_security_group_ids = [aws_security_group.node.id]
  iam_instance_profile {
    name = aws_iam_instance_profile.node.name
  }
  metadata_options {
    http_tokens                 = "required" # IMDSv2 only
    http_put_response_hop_limit = 1          # apps cannot reach it through a hop
  }
  block_device_mappings {
    device_name = "/dev/sda1"
    ebs {
      volume_size = 16
      volume_type = "gp3"
      encrypted   = true
    }
  }
  user_data = base64encode(templatefile("${path.module}/files/cloud-init.yaml.tftpl", {
    region      = var.region
    bucket      = var.release_bucket
    release_sha = var.release_sha
    domain      = var.domain
    cp_url      = "http://${aws_lb.cp.dns_name}:8090"
    dev_login   = var.dev_login
  }))
  tag_specifications {
    resource_type = "instance"
    tags          = { Name = "haven-ha-node" }
  }
}

resource "aws_autoscaling_group" "nodes" {
  name                      = "haven-ha"
  min_size                  = var.instances
  max_size                  = var.instances + 1 # room for a rolling replacement
  desired_capacity          = var.instances
  vpc_zone_identifier       = aws_subnet.public[*].id
  target_group_arns         = [aws_lb_target_group.router.arn, aws_lb_target_group.cp.arn]
  health_check_type         = "EC2" # the control-plane group is healthy only on the leader, so not "ELB"
  health_check_grace_period = 300
  launch_template {
    id      = aws_launch_template.node.id
    version = aws_launch_template.node.latest_version
  }
  instance_refresh {
    strategy = "Rolling"
    preferences {
      min_healthy_percentage = 50
    }
  }
}
