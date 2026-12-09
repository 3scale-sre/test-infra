# GitHub webhook relay

Carries the `3scale-sre` organization Prow webhook into the private `pro-base-rosa`
cluster without a public inbound path for it.

```mermaid
flowchart LR
    GH[GitHub org webhook<br/>all events] -->|HTTPS POST| GW[API Gateway HTTP API]
    GW --> L[ingress Lambda<br/>HMAC-SHA256 check]
    L -->|202 after SQS accepts| Q[SQS queue]
    Q -. 5 receives .-> D[DLQ]
    F[forwarder<br/>pro-base-rosa / prow] -->|long poll, delete on 2xx| Q
    F -->|original bytes + headers| H[hook.prow.svc:8888/hook]
```

| Piece | Where it lives |
|---|---|
| `cmd/ingress`, `cmd/forwarder`, `internal/*` | this module (`github-webhook-relay/`) |
| AWS resources (module) | [`terraform/modules/github-webhook-relay/`](../terraform/modules/github-webhook-relay/README.md) |
| AWS deployment (calling root, state) | `3scale-sre/platform` `terraform/aws/3scale-mgmt/pro-base-rosa/github-webhook-relay-prow/` |
| Forwarder workload | [`manifests/prow/github-webhook-relay/`](../manifests/prow/github-webhook-relay) |
| CI | `.github/workflows/webhook-relay-{check,publish}.yaml` |
| Operations | [docs/operations.md](docs/operations.md) |
| Tekton instance (second, independent deployment of the same code) | [docs/operations.md §8](docs/operations.md); platform root `github-webhook-relay-tekton/`, forwarder in `3scale-saas` `manifests/3scale-pipelines/overlays/pro-base/rosa/github-webhook-relay/` |

## Behaviour in one page

- **Ingress** accepts only `POST` on its configured route (`ROUTE_PATH`; `/webhooks/prow` by
  default, `/webhooks/tekton` for the Tekton instance) with `Content-Type: application/json`,
  validates `X-Hub-Signature-256` against the secret in Secrets Manager (read on every
  request, so rotation needs no restart), and enqueues a versioned envelope holding the
  **original body bytes** (base64) plus an allowlist of headers (`Content-Type`,
  `User-Agent`, `X-GitHub-*`, `X-Hub-Signature`, `X-Hub-Signature-256`). It never
  re-serializes or re-signs anything. It does not filter on repository, event or action:
  events without a `repository` field (organization, installation, ...) pass. An
  authenticated `ping` is answered `200` and not queued.
  `202` means *SQS accepted it*, nothing more.
- **Forwarder** is a single-worker `Run(ctx)` loop (no CRD, controller-runtime or
  leader election). It POSTs the original bytes and headers to the hook with a 10 s
  timeout and no redirects, and **deletes the message only after a 2xx**. Any other
  outcome (network error, timeout, 3xx/4xx/5xx, undecodable message) leaves the message
  to SQS: after 5 receives it moves to the DLQ. A 2xx from the hook means *accepted*;
  Prow processes the event asynchronously.
- Delivery is **at-least-once and unordered**. There is no deduplication state.

| Ingress response | Meaning |
|---|---|
| 202 | enqueued |
| 200 `pong` | authenticated ping, not queued |
| 401 | missing/invalid `X-Hub-Signature-256` |
| 400 | empty/malformed body, or missing `X-GitHub-Event`/`X-GitHub-Delivery` after authentication |
| 404 | wrong method or path |
| 413 | body over 512 KiB, or envelope over the 1 MiB queue limit |
| 415 | content type is not exactly `application/json` (Prow's hook requires the same) |
| 500 / 502 | secret read failure / enqueue failure (GitHub shows the delivery as failed) |

## Develop

```sh
make test            # unit tests (-race)
make vet fmt-check staticcheck
make lambda-zip      # dist/bootstrap.zip, .sha256, build.json (deterministic)
make image           # forwarder image, scratch + CA bundle + nonroot
```

`make integration` runs the **real binaries**: the Lambda `bootstrap` is invoked through a
fake Lambda Runtime API with API Gateway v2 events, the forwarder talks to an SQS
wire-protocol server (ElasticMQ), and the destination enforces Prow's hook rules. It
covers byte/HMAC preservation (text and base64 bodies), invalid signatures, the size
cap, retry, dead-lettering and backlog recovery. The target starts and removes its own
ElasticMQ container (`CONTAINER=podman` works). It cannot prove real AWS behaviour
(STS web identity, IAM, API Gateway); that
is checked after deployment, see the operations guide.

## Logging

JSON logs carry the delivery id, event type, repository (when present), result/status
and error class. Request bodies, signatures and credentials are never logged.
