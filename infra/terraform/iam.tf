# Instance role: Session Manager, pull from the one ECR repository, read /allowance/prod.
# AmazonSSMManagedInstanceCore also allows ssm:GetParameter on *, so the instance can read
# any String parameter in the account; SecureStrings elsewhere stay sealed by the KMS grant.

resource "aws_iam_role" "instance" {
  name = "allowance-instance"
  assume_role_policy = jsonencode({
    Version = "2012-10-17"
    Statement = [{
      Effect    = "Allow"
      Principal = { Service = "ec2.amazonaws.com" }
      Action    = "sts:AssumeRole"
    }]
  })
}

resource "aws_iam_role_policy_attachment" "instance_ssm_core" {
  role       = aws_iam_role.instance.name
  policy_arn = "arn:aws:iam::aws:policy/AmazonSSMManagedInstanceCore"
}

resource "aws_iam_role_policy" "instance" {
  name = "allowance-instance"
  role = aws_iam_role.instance.id
  policy = jsonencode({
    Version = "2012-10-17"
    Statement = [
      { Effect = "Allow", Action = "ecr:GetAuthorizationToken", Resource = "*" },
      {
        Effect   = "Allow"
        Action   = ["ecr:BatchGetImage", "ecr:GetDownloadUrlForLayer", "ecr:BatchCheckLayerAvailability"]
        Resource = aws_ecr_repository.gateway.arn
      },
      {
        Effect   = "Allow"
        Action   = ["ssm:GetParametersByPath", "ssm:GetParameters", "ssm:GetParameter"]
        Resource = [local.param_arn, "${local.param_arn}/*"]
      },
      {
        # SecureStrings use the AWS managed aws/ssm key, whose ARN exists only after the
        # first SecureString; the conditions scope the grant to these parameters instead.
        Effect   = "Allow"
        Action   = "kms:Decrypt"
        Resource = "*"
        Condition = {
          StringEquals = { "kms:ViaService" = "ssm.${var.region}.amazonaws.com" }
          StringLike   = { "kms:EncryptionContext:PARAMETER_ARN" = "${local.param_arn}/*" }
        }
      },
    ]
  })
}

resource "aws_iam_instance_profile" "gateway" {
  name = "allowance-instance"
  role = aws_iam_role.instance.name
}

resource "aws_iam_role" "dlm" {
  name = "allowance-dlm"
  assume_role_policy = jsonencode({
    Version = "2012-10-17"
    Statement = [{
      Effect    = "Allow"
      Principal = { Service = "dlm.amazonaws.com" }
      Action    = "sts:AssumeRole"
    }]
  })
}

resource "aws_iam_role_policy_attachment" "dlm" {
  role       = aws_iam_role.dlm.name
  policy_arn = "arn:aws:iam::aws:policy/service-role/AWSDataLifecycleManagerServiceRole"
}

# Deploy role: assumed only by the deploy workflow on main, started by github_deployer_id.
# It pushes to the ECR repository and runs AWS-RunShellScript on the instance, which makes
# it root there, able to read every /allowance/prod secret.

resource "aws_iam_openid_connect_provider" "github" {
  count          = var.github_oidc_provider_arn == "" ? 1 : 0
  url            = "https://token.actions.githubusercontent.com"
  client_id_list = ["sts.amazonaws.com"]
}

locals {
  github_oidc_provider_arn = var.github_oidc_provider_arn != "" ? var.github_oidc_provider_arn : aws_iam_openid_connect_provider.github[0].arn
}

resource "aws_iam_role" "deploy" {
  name = "allowance-deploy"
  assume_role_policy = jsonencode({
    Version = "2012-10-17"
    Statement = [{
      Effect    = "Allow"
      Principal = { Federated = local.github_oidc_provider_arn }
      Action    = "sts:AssumeRoleWithWebIdentity"
      # The sub of a job with no environment names its ref. The workflow and actor_id
      # claims pin it to the deploy workflow, dispatched by its owner.
      Condition = {
        StringEquals = {
          "token.actions.githubusercontent.com:aud"      = "sts.amazonaws.com"
          "token.actions.githubusercontent.com:sub"      = "${var.github_oidc_sub_prefix}:ref:refs/heads/main"
          "token.actions.githubusercontent.com:workflow" = "deploy"
          "token.actions.githubusercontent.com:actor_id" = var.github_deployer_id
        }
      }
    }]
  })
}

resource "aws_iam_role_policy" "deploy" {
  name = "allowance-deploy"
  role = aws_iam_role.deploy.id
  policy = jsonencode({
    Version = "2012-10-17"
    Statement = [
      { Effect = "Allow", Action = "ecr:GetAuthorizationToken", Resource = "*" },
      {
        Effect = "Allow"
        Action = [
          "ecr:BatchCheckLayerAvailability", "ecr:BatchGetImage", "ecr:GetDownloadUrlForLayer", "ecr:DescribeImages",
          "ecr:InitiateLayerUpload", "ecr:UploadLayerPart", "ecr:CompleteLayerUpload", "ecr:PutImage",
        ]
        Resource = aws_ecr_repository.gateway.arn
      },
      {
        Effect = "Allow"
        Action = "ssm:SendCommand"
        Resource = [
          aws_instance.gateway.arn,
          "arn:aws:ssm:${var.region}::document/AWS-RunShellScript",
        ]
      },
      # Neither action has resource-level permissions, so the role can read the output of,
      # and cancel, any Run Command in the account. Deploy output must never print secrets.
      { Effect = "Allow", Action = ["ssm:GetCommandInvocation", "ssm:CancelCommand"], Resource = "*" },
      { Effect = "Allow", Action = "ssm:GetParameter", Resource = aws_ssm_parameter.domain.arn },
    ]
  })
}
