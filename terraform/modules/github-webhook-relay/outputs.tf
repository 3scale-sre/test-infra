output "endpoint_url" {
  description = "Full webhook URL including the route path (GitHub payload URL)."
  value       = "${aws_apigatewayv2_api.this.api_endpoint}${var.route_path}"
}

output "queue_url" {
  description = "URL of the source queue."
  value       = aws_sqs_queue.source.id
}

output "queue_arn" {
  description = "ARN of the source queue."
  value       = aws_sqs_queue.source.arn
}

output "dlq_url" {
  description = "URL of the dead-letter queue."
  value       = aws_sqs_queue.dlq.id
}

output "dlq_arn" {
  description = "ARN of the dead-letter queue."
  value       = aws_sqs_queue.dlq.arn
}

output "secret_arn" {
  description = "ARN of the webhook HMAC secret (metadata only; value is provisioned out of band)."
  value       = aws_secretsmanager_secret.webhook.arn
}

output "forwarder_role_arn" {
  description = "ARN of the IAM role assumed by the forwarder via web identity."
  value       = aws_iam_role.forwarder.arn
}

output "lambda_deploy_role_arn" {
  description = "Role the publish workflow assumes to deploy the ingress code (GitHub OIDC)."
  value       = aws_iam_role.github_lambda_deploy.arn
}
