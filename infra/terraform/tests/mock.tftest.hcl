# terraform test with a mocked AWS provider: no credentials, nothing created.
mock_provider "aws" {
  override_data {
    target = data.aws_ec2_instance_type_offerings.gateway
    values = { locations = ["us-east-1c", "us-east-1a"] }
  }
  override_data {
    target = data.aws_caller_identity.current
    values = { account_id = "123456789012" }
  }
  override_data {
    target = data.aws_ssm_parameter.al2023_arm64
    values = { value = "ami-0123456789abcdef0" }
  }
  override_resource {
    target = aws_eip.gateway
    values = { public_ip = "203.0.113.7" }
  }
  override_resource {
    target = aws_iam_role.dlm
    values = { arn = "arn:aws:iam::123456789012:role/allowance-dlm" }
  }
  override_resource {
    target = aws_ebs_volume.data
    values = { id = "vol-0123456789abcdef0" }
  }
}

variables {
  budget_email = "alerts@example.com"
}

run "defaults" {
  command = apply

  assert {
    condition     = aws_ssm_parameter.domain.value == "203.0.113.7.sslip.io" && aws_ssm_parameter.domain.type == "String"
    error_message = "DOMAIN defaults to <eip>.sslip.io as a String"
  }
  assert {
    condition     = aws_ssm_parameter.acme_email.name == "/allowance/prod/ACME_EMAIL" && aws_ssm_parameter.acme_email.value == "alerts@example.com" && aws_ssm_parameter.acme_email.type == "String"
    error_message = "ACME_EMAIL defaults to budget_email as a String"
  }
  assert {
    condition     = length(aws_vpc_security_group_ingress_rule.bench) == 0 && length(aws_vpc_security_group_ingress_rule.web) == 2
    error_message = "bench ports closed by default; web is 80 and 443"
  }
  assert {
    condition = jsondecode(aws_iam_role.deploy.assume_role_policy).Statement[0].Condition.StringEquals == {
      "token.actions.githubusercontent.com:aud"      = "sts.amazonaws.com"
      "token.actions.githubusercontent.com:sub"      = "repo:abmbodj@93449335/Allowance@1461678353:ref:refs/heads/main"
      "token.actions.githubusercontent.com:workflow" = "deploy"
      "token.actions.githubusercontent.com:actor_id" = "93449335"
    }
    error_message = "the deploy role trusts only the deploy workflow on main, run by the owner"
  }
  assert {
    condition     = contains(jsondecode(aws_iam_role_policy.deploy.policy).Statement[3].Action, "ssm:CancelCommand")
    error_message = "the deploy role can cancel its command"
  }
  assert {
    condition     = length(aws_iam_openid_connect_provider.github) == 1
    error_message = "a new account gets a GitHub OIDC provider"
  }
  assert {
    condition     = aws_instance.gateway.credit_specification[0].cpu_credits == "standard" && aws_instance.gateway.disable_api_termination && aws_instance.gateway.metadata_options[0].http_tokens == "required"
    error_message = "instance: standard credits, termination protection, IMDSv2"
  }
  assert {
    condition     = aws_ebs_volume.data.encrypted && aws_ebs_volume.data.type == "gp3" && aws_ebs_volume.data.availability_zone == "us-east-1a" && aws_ebs_volume.data.tags.Snapshot == "allowance-data"
    error_message = "data volume: encrypted gp3 in the instance's AZ, tagged for DLM"
  }
  assert {
    condition     = aws_dlm_lifecycle_policy.data.policy_details[0].target_tags.Snapshot == "allowance-data" && aws_dlm_lifecycle_policy.data.policy_details[0].schedule[0].retain_rule[0].count == 7
    error_message = "DLM snapshots the data volume daily and keeps 7"
  }
  assert {
    condition     = strcontains(aws_instance.gateway.user_data, "nvme-Amazon_Elastic_Block_Store_vol0123456789abcdef0") && strcontains(aws_instance.gateway.user_data, "download/v5.1.4/docker-compose-linux-aarch64")
    error_message = "user_data waits for the data volume by its NVMe ID and installs Compose v5.1.4"
  }
  assert {
    condition     = aws_budgets_budget.monthly.limit_amount == "30" && length(aws_budgets_budget.monthly.notification) == 3 && !aws_budgets_budget.monthly.cost_types[0].include_credit
    error_message = "budget: 30 USD, three alerts, credits excluded"
  }
}

run "overrides" {
  command = apply

  variables {
    domain                   = "gateway.example.com"
    acme_email               = "certs@example.com"
    bench_cidr               = "198.51.100.9/32"
    github_oidc_provider_arn = "arn:aws:iam::123456789012:oidc-provider/token.actions.githubusercontent.com"
  }

  assert {
    condition     = aws_ssm_parameter.domain.value == "gateway.example.com" && aws_ssm_parameter.acme_email.value == "certs@example.com"
    error_message = "domain and acme_email override the defaults"
  }
  assert {
    condition     = toset([for r in aws_vpc_security_group_ingress_rule.bench : r.from_port]) == toset([18080, 19090, 19091]) && alltrue([for r in aws_vpc_security_group_ingress_rule.bench : r.cidr_ipv4 == "198.51.100.9/32"])
    error_message = "bench_cidr opens exactly the bench ports"
  }
  assert {
    condition     = length(aws_iam_openid_connect_provider.github) == 0 && jsondecode(aws_iam_role.deploy.assume_role_policy).Statement[0].Principal.Federated == var.github_oidc_provider_arn
    error_message = "an existing OIDC provider is reused, not created"
  }
}

run "bench_cidr_rejects_the_world" {
  command = plan

  variables {
    bench_cidr = "0.0.0.0/0"
  }

  expect_failures = [var.bench_cidr]
}
