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

variable "monthly_budget_usd" {
  description = "Monthly AWS cost budget in US dollars."
  type        = number
  default     = 20
}

variable "github_repository" {
  description = "owner/name of the repository whose production environment may deploy."
  type        = string
  default     = "abmbodj/allowance"
}

variable "bench_cidr" {
  description = "CIDR (such as 203.0.113.7/32) admitted to the bench ports 18080, 19090 and 19091. Empty keeps them closed."
  type        = string
  default     = ""
}
