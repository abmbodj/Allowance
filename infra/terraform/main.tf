data "aws_caller_identity" "current" {}

locals {
  account_id = data.aws_caller_identity.current.account_id
  domain     = var.domain != "" ? var.domain : "${aws_eip.gateway.public_ip}.sslip.io"
  # SSM parameters under this path become the gateway's environment; see deploy/prod/render-env.sh.
  param_path = "/allowance/prod"
  param_arn  = "arn:aws:ssm:${var.region}:${local.account_id}:parameter${local.param_path}"
}

resource "aws_ecr_repository" "gateway" {
  name                 = "allowance"
  image_tag_mutability = "IMMUTABLE"

  image_scanning_configuration {
    scan_on_push = true
  }
}

resource "aws_ecr_lifecycle_policy" "gateway" {
  repository = aws_ecr_repository.gateway.name
  policy = jsonencode({
    rules = [{
      rulePriority = 1
      description  = "Keep the last 10 images"
      selection    = { tagStatus = "any", countType = "imageCountMoreThan", countNumber = 10 }
      action       = { type = "expire" }
    }]
  })
}

# The value is not secret: every client sees it. Terraform owns it so the instance and the
# deploy workflow read the same hostname.
resource "aws_ssm_parameter" "domain" {
  name  = "${local.param_path}/DOMAIN"
  type  = "String"
  value = local.domain
}

resource "aws_ssm_parameter" "acme_email" {
  name  = "${local.param_path}/ACME_EMAIL"
  type  = "String"
  value = coalesce(var.acme_email, var.budget_email)
}

data "aws_vpc" "default" {
  default = true
}

data "aws_ec2_instance_type_offerings" "gateway" {
  location_type = "availability-zone"
  filter {
    name   = "instance-type"
    values = [var.instance_type]
  }
}

data "aws_subnet" "gateway" {
  vpc_id            = data.aws_vpc.default.id
  availability_zone = sort(data.aws_ec2_instance_type_offerings.gateway.locations)[0]
  default_for_az    = true
}

data "aws_ssm_parameter" "al2023_arm64" {
  name = "/aws/service/ami-amazon-linux-latest/al2023-ami-kernel-default-arm64"
}

resource "aws_security_group" "gateway" {
  name        = "allowance-gateway"
  description = "HTTP and HTTPS to Caddy; bench ports only from bench_cidr. No SSH."
  vpc_id      = data.aws_vpc.default.id
}

resource "aws_vpc_security_group_ingress_rule" "web" {
  for_each          = toset(["80", "443"])
  security_group_id = aws_security_group.gateway.id
  cidr_ipv4         = "0.0.0.0/0"
  ip_protocol       = "tcp"
  from_port         = tonumber(each.value)
  to_port           = tonumber(each.value)
}

resource "aws_vpc_security_group_ingress_rule" "bench" {
  for_each          = toset(var.bench_cidr == "" ? [] : ["18080", "19090", "19091"])
  security_group_id = aws_security_group.gateway.id
  cidr_ipv4         = var.bench_cidr
  ip_protocol       = "tcp"
  from_port         = tonumber(each.value)
  to_port           = tonumber(each.value)
}

# Providers, Supabase, ECR, SSM and Let's Encrypt are all outbound.
resource "aws_vpc_security_group_egress_rule" "all" {
  security_group_id = aws_security_group.gateway.id
  cidr_ipv4         = "0.0.0.0/0"
  ip_protocol       = "-1"
}

resource "aws_instance" "gateway" {
  ami                    = data.aws_ssm_parameter.al2023_arm64.value
  instance_type          = var.instance_type
  subnet_id              = data.aws_subnet.gateway.id
  vpc_security_group_ids = [aws_security_group.gateway.id]
  iam_instance_profile   = aws_iam_instance_profile.gateway.name

  user_data = templatefile("${path.module}/user_data.sh.tftpl", {
    region          = var.region
    compose_version = "v5.1.4"
    compose_sha256  = "d4fb48b72857810314d3ee77123c89954101844efa4788031221f4c370495946"
    data_volume     = replace(aws_ebs_volume.data.id, "-", "")
  })

  # Standard mode throttles to the 20% baseline when credits run out instead of billing
  # surplus credits.
  credit_specification {
    cpu_credits = "standard"
  }
  disable_api_termination = true

  # Hop limit 1 keeps containers, one network hop further, off the instance role's credentials.
  metadata_options {
    http_tokens                 = "required"
    http_put_response_hop_limit = 1
  }

  root_block_device {
    volume_type = "gp3"
    volume_size = 20
    encrypted   = true
  }

  tags = { Name = "allowance-gateway" }

  # Redis lives on the data volume, but a replacement still means downtime and a fresh
  # bootstrap. A new AMI, bootstrap script or default subnet applies only to an instance
  # replaced on purpose, after removing prevent_destroy and disable_api_termination.
  lifecycle {
    prevent_destroy = true
    ignore_changes  = [ami, user_data, subnet_id]
  }
}

# Redis's budget counters and Caddy's certificates, kept apart from the instance so they
# survive its replacement. DLM snapshots it daily.
resource "aws_ebs_volume" "data" {
  availability_zone = data.aws_subnet.gateway.availability_zone
  type              = "gp3"
  size              = 4
  encrypted         = true
  tags              = { Name = "allowance-data", Snapshot = "allowance-data" }

  lifecycle {
    prevent_destroy = true
    ignore_changes  = [availability_zone]
  }
}

resource "aws_volume_attachment" "data" {
  device_name = "/dev/sdf"
  volume_id   = aws_ebs_volume.data.id
  instance_id = aws_instance.gateway.id
}

resource "aws_dlm_lifecycle_policy" "data" {
  description        = "allowance data volume daily keep 7"
  execution_role_arn = aws_iam_role.dlm.arn
  state              = "ENABLED"

  policy_details {
    resource_types = ["VOLUME"]
    target_tags    = { Snapshot = "allowance-data" }

    schedule {
      name      = "daily"
      copy_tags = true

      create_rule {
        interval      = 24
        interval_unit = "HOURS"
        times         = ["03:00"]
      }

      retain_rule {
        count = 7
      }
    }
  }
}

resource "aws_eip" "gateway" {
  domain = "vpc"
  tags   = { Name = "allowance-gateway" }
}

resource "aws_eip_association" "gateway" {
  instance_id   = aws_instance.gateway.id
  allocation_id = aws_eip.gateway.id
}

resource "aws_budgets_budget" "monthly" {
  name         = "allowance-monthly"
  budget_type  = "COST"
  limit_amount = tostring(var.monthly_budget_usd)
  limit_unit   = "USD"
  time_unit    = "MONTHLY"

  # Credits would hide the spend until they run out.
  cost_types {
    include_credit = false
  }

  dynamic "notification" {
    for_each = { "ACTUAL-80" = 80, "ACTUAL-100" = 100, "FORECASTED-100" = 100 }
    content {
      comparison_operator        = "GREATER_THAN"
      threshold                  = notification.value
      threshold_type             = "PERCENTAGE"
      notification_type          = split("-", notification.key)[0]
      subscriber_email_addresses = [var.budget_email]
    }
  }
}
