# Haven's first home on AWS: one instance in the default VPC, reached only on
# ports 80 and 443. No SSH: administration goes through SSM Session Manager,
# so there is no key to leak and no port 22 to scan. Releases are built by
# GitHub Actions, stored in a private S3 bucket and installed over SSM.

data "aws_caller_identity" "me" {}

data "aws_vpc" "default" {
  default = true
}

# Ubuntu 24.04 LTS for Arm, the image Canonical publishes for this region.
data "aws_ssm_parameter" "ubuntu" {
  name = "/aws/service/canonical/ubuntu/server/24.04/stable/current/arm64/hvm/ebs-gp3/ami-id"
}

resource "aws_eip" "haven" {
  domain = "vpc"
  tags   = { Name = "haven" }
}

locals {
  domain = var.domain != "" ? var.domain : "${replace(aws_eip.haven.public_ip, ".", "-")}.sslip.io"
  bucket = "haven-releases-${data.aws_caller_identity.me.account_id}"
}

resource "aws_security_group" "haven" {
  name        = "haven"
  description = "Haven: HTTP and HTTPS in, anything out"
  vpc_id      = data.aws_vpc.default.id

  ingress {
    description      = "HTTP (redirects to HTTPS, and certificate challenges)"
    from_port        = 80
    to_port          = 80
    protocol         = "tcp"
    cidr_blocks      = ["0.0.0.0/0"]
    ipv6_cidr_blocks = ["::/0"]
  }
  ingress {
    description      = "HTTPS"
    from_port        = 443
    to_port          = 443
    protocol         = "tcp"
    cidr_blocks      = ["0.0.0.0/0"]
    ipv6_cidr_blocks = ["::/0"]
  }
  egress {
    from_port        = 0
    to_port          = 0
    protocol         = "-1"
    cidr_blocks      = ["0.0.0.0/0"]
    ipv6_cidr_blocks = ["::/0"]
  }
}

resource "aws_instance" "haven" {
  ami                    = data.aws_ssm_parameter.ubuntu.value
  instance_type          = var.instance_type
  vpc_security_group_ids = [aws_security_group.haven.id]
  iam_instance_profile   = aws_iam_instance_profile.haven.name

  # Instance metadata only with a session token (IMDSv2), and one network hop,
  # so a server-side request forgery in an app cannot read the role's keys.
  metadata_options {
    http_tokens                 = "required"
    http_put_response_hop_limit = 1
  }

  root_block_device {
    volume_type = "gp3"
    volume_size = 20
    encrypted   = true
  }

  user_data = templatefile("${path.module}/files/cloud-init.yaml.tftpl", {
    domain      = local.domain
    acme_email  = var.acme_email
    bucket      = local.bucket
    region      = var.region
    sleep_after = var.sleep_after
    oidc_issuer = var.oidc_issuer
    deploy_sh   = file("${path.module}/files/deploy.sh")
  })
  # Changing the boot script must not replace the instance and lose its data.
  user_data_replace_on_change = false

  tags = { Name = "haven" }

  lifecycle {
    ignore_changes = [ami, user_data]
  }
}

resource "aws_eip_association" "haven" {
  instance_id   = aws_instance.haven.id
  allocation_id = aws_eip.haven.id
}

# If the hardware under the instance fails, AWS moves it to healthy hardware,
# keeping its disk, address and identity.
resource "aws_cloudwatch_metric_alarm" "recover" {
  alarm_name          = "haven-recover"
  namespace           = "AWS/EC2"
  metric_name         = "StatusCheckFailed_System"
  dimensions          = { InstanceId = aws_instance.haven.id }
  statistic           = "Maximum"
  period              = 60
  evaluation_periods  = 2
  comparison_operator = "GreaterThanOrEqualToThreshold"
  threshold           = 1
  alarm_actions       = ["arn:aws:automate:${var.region}:ec2:recover"]
}
