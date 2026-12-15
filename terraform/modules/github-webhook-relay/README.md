# github-webhook-relay Terraform module

AWS side of the GitHub webhook relay (see `github-webhook-relay/README.md`): HTTP API ->
ingress Lambda -> SQS queue + DLQ, the webhook secret (metadata only) and the IAM role the
in-cluster forwarder assumes through web identity.

The module has no backend and no provider block. The caller selects account/region and
supplies an existing IAM OIDC provider; the module never creates one.

## Caller supplies

- `aws` provider (>= 5.97) and Terraform >= 1.11.
- `lambda_zip_path`: local path to the CI-built `bootstrap.zip` (artifact
  `lambda-<full commit SHA>`, checksum verified by the caller). Terraform creates the function
  from it and, once a root carries this module's `ignore_changes`, stops tracking the code.
- `oidc_provider_arn` / `oidc_issuer` of the cluster running the forwarder.

## Secret value

Terraform creates the Secrets Manager secret only. The HMAC token is provisioned out of band
(`aws secretsmanager put-secret-value`) so it never enters configuration, state or outputs.
The Lambda reads it on every invocation.

## Inputs

| Name | Default | Description |
|---|---|---|
| `name` | required | Name prefix of all resources |
| `tags` | `{}` | Tags merged into all taggable resources |
| `lambda_zip_path` | required | Path to `bootstrap.zip` |
| `oidc_provider_arn` | required | Existing IAM OIDC provider ARN |
| `oidc_issuer` | required | Issuer host/path, no scheme |
| `service_account_namespace` | `prow` | Forwarder ServiceAccount namespace |
| `service_account_name` | `github-webhook-relay` | Forwarder ServiceAccount name |
| `route_path` | `/webhooks/prow` | Path of the single `POST` route |
| `secret_name` | `<name>/webhook-secret` | Secrets Manager secret name |
| `secret_recovery_window_in_days` | `7` | Secret deletion recovery window |
| `max_body_bytes` | `524288` | Lambda `MAX_BODY_BYTES` |
| `max_message_bytes` | `1048576` | Lambda `MAX_MESSAGE_BYTES` |
| `lambda_timeout_seconds` | `8` | Lambda timeout |
| `lambda_memory_mb` | `128` | Lambda memory |
| `log_retention_days` | `30` | Lambda and API access log retention |
| `api_throttling_burst_limit` | `200` | Default route burst limit |
| `api_throttling_rate_limit` | `100` | Default route rate limit |
| `queue_max_message_size` | `1048576` | Max message size (both queues) |
| `queue_visibility_timeout_seconds` | `60` | Source queue visibility timeout |
| `queue_message_retention_seconds` | `345600` | Source queue retention (4 days) |
| `queue_receive_wait_time_seconds` | `20` | Source queue long-poll wait |
| `dlq_message_retention_seconds` | `1209600` | DLQ retention (14 days) |
| `dlq_max_receive_count` | `5` | Receives before moving to the DLQ |
| `github_oidc_provider_arn` | `null` | Account's GitHub Actions OIDC provider; looked up by URL when null |
| `github_repository` | `3scale-sre/test-infra` | Repository allowed to deploy the ingress code |
| `github_branch` | `main` | Branch whose workflow may assume the deploy role |

## GitHub deployment identity

The module creates one extra role for the publish workflow, separate from the forwarder's
service-account role: it is federated to `token.actions.githubusercontent.com`, trusted only
for `repo:<github_repository>:ref:refs/heads/<github_branch>` with audience
`sts.amazonaws.com`, and may call `lambda:UpdateFunctionCode` and
`lambda:GetFunctionConfiguration` on this module's ingress function and nothing else. It needs
no `iam:PassRole`, no configuration updates and no access to state, queues or secrets.

The provider itself is never created here — two calling roots would race for the same URL —
so it is looked up by `url` unless `github_oidc_provider_arn` is passed in.

## Outputs

| Name | Description |
|---|---|
| `endpoint_url` | Full webhook URL including the route path |
| `queue_url` / `queue_arn` | Source queue |
| `dlq_url` / `dlq_arn` | Dead-letter queue |
| `secret_arn` | Webhook secret (no value) |
| `forwarder_role_arn` | Role for the forwarder's `AWS_ROLE_ARN` |
| `lambda_deploy_role_arn` | Role the publish workflow assumes to deploy the ingress code (GitHub OIDC) |

## Tests

```sh
cd terraform/modules/github-webhook-relay
terraform init -backend=false
terraform test
```

Tests use a mock AWS provider (no credentials) and `tests/fixtures/bootstrap.zip`, a tiny
placeholder that is not the real Lambda artifact.
