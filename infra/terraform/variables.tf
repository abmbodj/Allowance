variable "region" {
  description = "AWS region for every resource."
  type        = string
  default     = "us-east-1"
}

variable "instance_type" {
  description = "An arm64 (Graviton) type: the deploy workflow builds linux/arm64 images."
  type        = string
  default     = "t4g.small"
}

variable "domain" {
  description = "Public hostname for the gateway. Empty uses <elastic-ip>.sslip.io."
  type        = string
  default     = ""
}

variable "budget_email" {
  description = "Address that gets the monthly budget alerts. Set it in terraform.tfvars, which git ignores."
  type        = string
}

variable "acme_email" {
  description = "ACME account email for Caddy, which lets it fall back to ZeroSSL. Empty uses budget_email."
  type        = string
  default     = ""
}

variable "monthly_budget_usd" {
  description = "Monthly AWS cost budget in US dollars. The stack's baseline is about 18; see docs/deploy.md."
  type        = number
  default     = 30
}

variable "github_oidc_sub_prefix" {
  description = "The repository part of the sub claim in this repository's GitHub OIDC tokens: sub_claim_prefix from GET repos/OWNER/REPO/actions/oidc/customization/sub."
  type        = string
  default     = "repo:abmbodj@93449335/allowance@1461678353"
}

variable "github_deployer_id" {
  description = "Numeric GitHub user ID (the actor_id claim) whose workflow runs may assume the deploy role."
  type        = string
  default     = "93449335"
}

variable "github_oidc_provider_arn" {
  description = "ARN of the account's existing token.actions.githubusercontent.com provider. Empty creates one; an account holds only one."
  type        = string
  default     = ""
}

variable "bench_cidr" {
  description = "CIDR (such as 203.0.113.7/32) admitted to the bench ports 18080, 19090 and 19091. Empty keeps them closed."
  type        = string
  default     = ""

  validation {
    condition     = var.bench_cidr == "" || (can(cidrnetmask(var.bench_cidr)) && try(tonumber(split("/", var.bench_cidr)[1]) >= 8, false))
    error_message = "bench_cidr must be an IPv4 CIDR with a prefix of /8 or longer, such as 203.0.113.7/32."
  }
}
