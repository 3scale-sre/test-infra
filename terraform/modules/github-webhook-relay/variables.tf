variable "name" {
  description = "Name prefix for all resources created by the module."
  type        = string
}

variable "tags" {
  description = "Tags merged into every taggable resource."
  type        = map(string)
  default     = {}
}

variable "lambda_zip_path" {
  description = "Local path to the ingress Lambda bootstrap.zip (artifact built by CI)."
  type        = string
}

variable "oidc_provider_arn" {
  description = "ARN of the existing IAM OIDC provider of the cluster running the forwarder."
  type        = string
}

variable "oidc_issuer" {
  description = "OIDC issuer host/path of the cluster, without scheme (used in the trust policy condition keys)."
  type        = string

  validation {
    condition     = !startswith(var.oidc_issuer, "https://") && !startswith(var.oidc_issuer, "http://")
    error_message = "oidc_issuer must not include a URL scheme."
  }
}

variable "service_account_namespace" {
  description = "Namespace of the forwarder ServiceAccount."
  type        = string
  default     = "prow"
}

variable "service_account_name" {
  description = "Name of the forwarder ServiceAccount."
  type        = string
  default     = "github-webhook-relay"
}

variable "route_path" {
  description = "Path of the single POST route exposed by the HTTP API."
  type        = string
  default     = "/webhooks/prow"

  validation {
    condition     = startswith(var.route_path, "/")
    error_message = "route_path must start with '/'."
  }
}

variable "secret_name" {
  description = "Name of the Secrets Manager secret holding the webhook HMAC token. Defaults to \"<name>/webhook-secret\"."
  type        = string
  default     = null
}

variable "secret_recovery_window_in_days" {
  description = "Recovery window of the Secrets Manager secret on deletion."
  type        = number
  default     = 7
}

variable "max_body_bytes" {
  description = "Maximum accepted webhook body size in bytes (Lambda MAX_BODY_BYTES)."
  type        = number
  default     = 524288
}

variable "max_message_bytes" {
  description = "Maximum SQS message size the Lambda will enqueue (Lambda MAX_MESSAGE_BYTES)."
  type        = number
  default     = 1048576
}

variable "lambda_timeout_seconds" {
  description = "Ingress Lambda timeout."
  type        = number
  default     = 8
}

variable "lambda_memory_mb" {
  description = "Ingress Lambda memory size."
  type        = number
  default     = 128
}

variable "log_retention_days" {
  description = "Retention of the Lambda and API access log groups."
  type        = number
  default     = 30
}

variable "api_throttling_burst_limit" {
  description = "Default route burst limit of the HTTP API stage."
  type        = number
  default     = 200
}

variable "api_throttling_rate_limit" {
  description = "Default route steady-state request rate limit of the HTTP API stage."
  type        = number
  default     = 100
}

variable "queue_max_message_size" {
  description = "Maximum message size of the queues in bytes."
  type        = number
  default     = 1048576
}

variable "queue_visibility_timeout_seconds" {
  description = "Visibility timeout of the source queue."
  type        = number
  default     = 60
}

variable "queue_message_retention_seconds" {
  description = "Message retention of the source queue."
  type        = number
  default     = 345600
}

variable "queue_receive_wait_time_seconds" {
  description = "Long-poll wait time of the source queue."
  type        = number
  default     = 20
}

variable "dlq_message_retention_seconds" {
  description = "Message retention of the dead-letter queue."
  type        = number
  default     = 1209600
}

variable "dlq_max_receive_count" {
  description = "Receives of a message on the source queue before it moves to the DLQ."
  type        = number
  default     = 5
}

variable "github_oidc_provider_arn" {
  description = <<-EOT
    ARN of the account's GitHub Actions OIDC provider
    (https://token.actions.githubusercontent.com). Leave null to look up the existing
    provider by URL; the module never creates it, because both calling roots would race for
    the same provider.
  EOT
  type        = string
  default     = null
}

variable "github_repository" {
  description = "GitHub repository allowed to deploy the ingress code, as owner/name."
  type        = string
  default     = "3scale-sre/test-infra"

  validation {
    condition     = can(regex("^[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+$", var.github_repository))
    error_message = "github_repository must be owner/name."
  }
}

variable "github_branch" {
  description = "Branch of that repository whose workflow may assume the deploy role."
  type        = string
  default     = "main"
}
