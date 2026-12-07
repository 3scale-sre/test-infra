resource "aws_cloudwatch_log_group" "lambda" {
  name              = "/aws/lambda/${var.name}-ingress"
  retention_in_days = var.log_retention_days
  tags              = var.tags
}

resource "aws_lambda_function" "ingress" {
  function_name    = "${var.name}-ingress"
  role             = aws_iam_role.lambda.arn
  runtime          = "provided.al2023"
  architectures    = ["x86_64"]
  handler          = "bootstrap"
  filename         = var.lambda_zip_path
  source_code_hash = filebase64sha256(var.lambda_zip_path)
  timeout          = var.lambda_timeout_seconds
  memory_size      = var.lambda_memory_mb

  environment {
    variables = {
      QUEUE_URL          = aws_sqs_queue.source.id
      WEBHOOK_SECRET_ARN = aws_secretsmanager_secret.webhook.arn
      ROUTE_PATH         = var.route_path
      MAX_BODY_BYTES     = tostring(var.max_body_bytes)
      MAX_MESSAGE_BYTES  = tostring(var.max_message_bytes)
    }
  }

  tags = var.tags

  depends_on = [aws_cloudwatch_log_group.lambda, aws_iam_role_policy.lambda]
}

resource "aws_lambda_runtime_management_config" "ingress" {
  function_name     = aws_lambda_function.ingress.function_name
  update_runtime_on = "Auto"
}
