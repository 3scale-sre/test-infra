resource "aws_iam_role" "lambda" {
  name = "${var.name}-ingress"
  assume_role_policy = jsonencode({
    Version = "2012-10-17"
    Statement = [{
      Effect    = "Allow"
      Principal = { Service = "lambda.amazonaws.com" }
      Action    = "sts:AssumeRole"
    }]
  })
  tags = var.tags
}

resource "aws_iam_role_policy" "lambda" {
  name = "ingress"
  role = aws_iam_role.lambda.id
  policy = jsonencode({
    Version = "2012-10-17"
    Statement = [
      {
        Effect   = "Allow"
        Action   = "sqs:SendMessage"
        Resource = aws_sqs_queue.source.arn
      },
      {
        Effect   = "Allow"
        Action   = "secretsmanager:GetSecretValue"
        Resource = aws_secretsmanager_secret.webhook.arn
      },
      {
        Effect   = "Allow"
        Action   = ["logs:CreateLogStream", "logs:PutLogEvents"]
        Resource = "${aws_cloudwatch_log_group.lambda.arn}:*"
      },
    ]
  })
}

resource "aws_iam_role" "forwarder" {
  name = "${var.name}-forwarder"
  assume_role_policy = jsonencode({
    Version = "2012-10-17"
    Statement = [{
      Effect    = "Allow"
      Principal = { Federated = var.oidc_provider_arn }
      Action    = "sts:AssumeRoleWithWebIdentity"
      Condition = {
        StringEquals = {
          "${var.oidc_issuer}:aud" = "sts.amazonaws.com"
          "${var.oidc_issuer}:sub" = "system:serviceaccount:${var.service_account_namespace}:${var.service_account_name}"
        }
      }
    }]
  })
  tags = var.tags
}

# Receive/delete on the source queue only; the DLQ is inspected and redriven by SRE.
resource "aws_iam_role_policy" "forwarder" {
  name = "consume"
  role = aws_iam_role.forwarder.id
  policy = jsonencode({
    Version = "2012-10-17"
    Statement = [{
      Effect   = "Allow"
      Action   = ["sqs:ReceiveMessage", "sqs:DeleteMessage"]
      Resource = aws_sqs_queue.source.arn
    }]
  })
}

# Deployment identity for the publish workflow. It is deliberately separate from the
# cluster's service-account OIDC role above: this one is federated to GitHub Actions, pinned
# to one repository and branch, and can do exactly one thing — replace the ingress code and
# read its configuration back so the workflow can verify the deployment.
data "aws_iam_openid_connect_provider" "github" {
  count = var.github_oidc_provider_arn == null ? 1 : 0
  url   = "https://token.actions.githubusercontent.com"
}

locals {
  github_oidc_provider_arn = var.github_oidc_provider_arn != null ? var.github_oidc_provider_arn : data.aws_iam_openid_connect_provider.github[0].arn
}

resource "aws_iam_role" "github_lambda_deploy" {
  name = "${var.name}-lambda-deploy"
  assume_role_policy = jsonencode({
    Version = "2012-10-17"
    Statement = [{
      Effect    = "Allow"
      Principal = { Federated = local.github_oidc_provider_arn }
      Action    = "sts:AssumeRoleWithWebIdentity"
      Condition = {
        StringEquals = {
          "token.actions.githubusercontent.com:aud" = "sts.amazonaws.com"
        }
        # Exact repository and branch, never an org-wide wildcard.
        StringLike = {
          "token.actions.githubusercontent.com:sub" = "repo:${var.github_repository}:ref:refs/heads/${var.github_branch}"
        }
      }
    }]
  })
  tags = var.tags
}

resource "aws_iam_role_policy" "github_lambda_deploy" {
  name = "ingress-code"
  role = aws_iam_role.github_lambda_deploy.id
  policy = jsonencode({
    Version = "2012-10-17"
    Statement = [{
      Effect = "Allow"
      # No iam:PassRole, no configuration updates, no Terraform state: the code is the only
      # thing this identity may change.
      Action   = ["lambda:UpdateFunctionCode", "lambda:GetFunctionConfiguration"]
      Resource = aws_lambda_function.ingress.arn
    }]
  })
}
