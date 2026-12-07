# Offline contract tests: security/consumer-visible properties only.
mock_provider "aws" {}

override_resource {
  target = aws_sqs_queue.source
  values = {
    id  = "https://sqs.us-east-1.amazonaws.com/123456789012/relay"
    arn = "arn:aws:sqs:us-east-1:123456789012:relay"
  }
}

override_resource {
  target = aws_sqs_queue.dlq
  values = {
    id  = "https://sqs.us-east-1.amazonaws.com/123456789012/relay-dlq"
    arn = "arn:aws:sqs:us-east-1:123456789012:relay-dlq"
  }
}

override_resource {
  target = aws_secretsmanager_secret.webhook
  values = {
    arn = "arn:aws:secretsmanager:us-east-1:123456789012:secret:relay/webhook-secret-AbCdEf"
  }
}

override_resource {
  target = aws_iam_role.forwarder
  values = {
    arn = "arn:aws:iam::123456789012:role/relay-forwarder"
  }
}

override_resource {
  target = aws_cloudwatch_log_group.lambda
  values = {
    arn = "arn:aws:logs:us-east-1:123456789012:log-group:/aws/lambda/relay-ingress"
  }
}

override_resource {
  target = aws_iam_role.lambda
  values = {
    arn = "arn:aws:iam::123456789012:role/relay-ingress"
  }
}

override_resource {
  target = aws_cloudwatch_log_group.api_access
  values = {
    arn = "arn:aws:logs:us-east-1:123456789012:log-group:/aws/vendedlogs/apigateway/relay"
  }
}

override_resource {
  target = aws_lambda_function.ingress
  values = {
    arn        = "arn:aws:lambda:us-east-1:123456789012:function:relay-ingress"
    invoke_arn = "arn:aws:apigateway:us-east-1:lambda:path/2015-03-31/functions/arn:aws:lambda:us-east-1:123456789012:function:relay-ingress/invocations"
  }
}

override_resource {
  target = aws_apigatewayv2_api.this
  values = {
    api_endpoint  = "https://abc123.execute-api.us-east-1.amazonaws.com"
    execution_arn = "arn:aws:execute-api:us-east-1:123456789012:abc123"
  }
}

variables {
  name              = "relay"
  lambda_zip_path   = "tests/fixtures/bootstrap.zip"
  oidc_provider_arn = "arn:aws:iam::123456789012:oidc-provider/oidc.example.com/abc"
  oidc_issuer       = "oidc.example.com/abc"
}

run "contract" {
  command = apply

  # Forwarder trust: web identity only, bound to audience and ServiceAccount.
  assert {
    condition = jsondecode(aws_iam_role.forwarder.assume_role_policy).Statement[0] == {
      Effect    = "Allow"
      Action    = "sts:AssumeRoleWithWebIdentity"
      Principal = { Federated = "arn:aws:iam::123456789012:oidc-provider/oidc.example.com/abc" }
      Condition = {
        StringEquals = {
          "oidc.example.com/abc:aud" = "sts.amazonaws.com"
          "oidc.example.com/abc:sub" = "system:serviceaccount:prow:github-webhook-relay"
        }
      }
    }
    error_message = "forwarder trust policy must be exact web-identity with aud and sub conditions"
  }

  assert {
    condition     = length(jsondecode(aws_iam_role.forwarder.assume_role_policy).Statement) == 1
    error_message = "forwarder trust policy must have a single statement"
  }

  # Forwarder: receive/delete on the source queue only, nothing on the DLQ.
  assert {
    condition = jsondecode(aws_iam_role_policy.forwarder.policy).Statement == [{
      Effect   = "Allow"
      Action   = ["sqs:ReceiveMessage", "sqs:DeleteMessage"]
      Resource = "arn:aws:sqs:us-east-1:123456789012:relay"
    }]
    error_message = "forwarder may only receive/delete on the source queue"
  }

  # Ingress Lambda: SendMessage on the one queue, secret read on the one secret.
  assert {
    condition = [
      for s in jsondecode(aws_iam_role_policy.lambda.policy).Statement : s.Resource
      if s.Action == "sqs:SendMessage"
    ] == ["arn:aws:sqs:us-east-1:123456789012:relay"]
    error_message = "SendMessage must be scoped to the source queue ARN"
  }

  assert {
    condition = [
      for s in jsondecode(aws_iam_role_policy.lambda.policy).Statement : s.Resource
      if s.Action == "secretsmanager:GetSecretValue"
    ] == ["arn:aws:secretsmanager:us-east-1:123456789012:secret:relay/webhook-secret-AbCdEf"]
    error_message = "GetSecretValue must be scoped to the webhook secret ARN"
  }

  # Redrive to the DLQ after 5 receives; only the source queue may redrive into it.
  assert {
    condition = jsondecode(aws_sqs_queue_redrive_policy.source.redrive_policy) == {
      deadLetterTargetArn = "arn:aws:sqs:us-east-1:123456789012:relay-dlq"
      maxReceiveCount     = 5
    }
    error_message = "source queue must redrive to the DLQ with maxReceiveCount 5"
  }

  assert {
    condition = jsondecode(aws_sqs_queue_redrive_allow_policy.dlq.redrive_allow_policy) == {
      redrivePermission = "byQueue"
      sourceQueueArns   = ["arn:aws:sqs:us-east-1:123456789012:relay"]
    }
    error_message = "DLQ must only allow redrive from the source queue"
  }

  # Both queues deny plaintext transport and are encrypted.
  assert {
    condition = alltrue([
      for p in [aws_sqs_queue_policy.source.policy, aws_sqs_queue_policy.dlq.policy] :
      one([for s in jsondecode(p).Statement : s if s.Effect == "Deny"]).Condition == { Bool = { "aws:SecureTransport" = "false" } }
    ])
    error_message = "both queues must deny aws:SecureTransport=false"
  }

  assert {
    condition     = aws_sqs_queue.source.sqs_managed_sse_enabled && aws_sqs_queue.dlq.sqs_managed_sse_enabled
    error_message = "both queues must use SSE-SQS"
  }

  # Lambda runtime and patching.
  assert {
    condition     = aws_lambda_function.ingress.runtime == "provided.al2023" && aws_lambda_runtime_management_config.ingress.update_runtime_on == "Auto"
    error_message = "Lambda must run provided.al2023 with automatic runtime updates"
  }

  # Single POST route, consumer-visible URL includes the path.
  assert {
    condition     = aws_apigatewayv2_route.webhook.route_key == "POST /webhooks/prow"
    error_message = "the only route must be POST /webhooks/prow"
  }

  assert {
    condition     = endswith(output.endpoint_url, "/webhooks/prow")
    error_message = "endpoint_url must include the route path"
  }

  # Invocation is limited to the API's single route.
  assert {
    condition     = aws_lambda_permission.api.source_arn == "arn:aws:execute-api:us-east-1:123456789012:abc123/*/POST/webhooks/prow"
    error_message = "invoke permission must be scoped to the POST route"
  }

  # The secret value is never managed by Terraform.
  assert {
    condition     = aws_secretsmanager_secret.webhook.name != "" && !strcontains(join("\n", [for f in fileset(".", "*.tf") : file(f)]), "aws_secretsmanager_secret_version")
    error_message = "the module must never manage a secret value"
  }
}

run "route_path_is_configurable" {
  command = apply

  variables {
    route_path = "/hooks/custom"
  }

  assert {
    condition     = aws_apigatewayv2_route.webhook.route_key == "POST /hooks/custom" && aws_lambda_function.ingress.environment[0].variables["ROUTE_PATH"] == "/hooks/custom"
    error_message = "route key and Lambda ROUTE_PATH must follow route_path"
  }
}
