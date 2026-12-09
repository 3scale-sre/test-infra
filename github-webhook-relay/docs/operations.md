# GitHub webhook relay — operations

Audience: SRE. Scope: the organization-level Prow webhook of `3scale-sre`
(all events) relayed through API Gateway → Lambda → SQS → forwarder → Prow hook, and,
as a second, fully separate instance, the `3scale-saas` `pull_request` repository webhook
relayed to the Tekton EventListener (section 8). Sections 1-7 describe the Prow instance.

This is a best-effort, low-maintenance transport. It is not exactly-once, ordered or
highly available, and a `202` from the edge does not mean Prow finished anything. Tide
and OWNERS checks are untouched and remain the merge authority.

## 1. Moving parts and who owns what

| Part | Owner repo | Path |
|---|---|---|
| Go code, image, Lambda ZIP, CI | `test-infra` | `github-webhook-relay/`, `.github/workflows/webhook-relay-*.yaml` |
| AWS resources (module) | `test-infra` | `terraform/modules/github-webhook-relay/` |
| Forwarder Deployment | `test-infra` (Argo app `prow`) | `manifests/prow/github-webhook-relay/` |
| AWS deployment, state, OIDC wiring | `platform` | `terraform/aws/3scale-mgmt/pro-base-rosa/github-webhook-relay-prow/` |
| Webhook configuration | GitHub org `3scale-sre` | Settings → Webhooks (needs `admin:org_hook`) |

AWS: management account, `us-east-1`. Applying Terraform is a manual SRE action from a
workstation; no AWS credential exists in GitHub Actions and none is needed.

## 2. What a merge to `main` produces

Every push to `main` (no path filter) runs `webhook-relay-publish`:

- image `quay.io/3scale-sre/github-webhook-relay:sha-<12 hex>` and its digest. A rerun
  reuses the existing tag; tags are never retargeted. **Publishing does not roll anything
  out.**
- GitHub Actions artifact `lambda-<12 hex>` (90 days): `bootstrap.zip`,
  `bootstrap.zip.sha256`, `build.json` (commit, run URL, image digest, ZIP sha256 hex and
  base64). The run summary shows the same values.

The ZIP is built deterministically from the commit (same toolchain → same bytes), so
the checksum identifies the commit's Lambda code. Download and archive the ZIP you apply;
artifacts expire.

PRs run `webhook-relay-check` (jobs `webhook-relay-go`, `-terraform`, `-image`,
`-manifests`) with no secrets and no registry login.

## 3. First-time provisioning (in order)

1. **Quay.** Create `quay.io/3scale-sre/github-webhook-relay` if the first publish run
   cannot create it. Confirm that the robot behind the org secrets `REGISTRY_USER` /
   `REGISTRY_PASSWORD` can push to it (visibility of the secrets is not proof of write
   access) and that the cluster can pull it (public repository, or a pull secret).
   Prefer a relay-only robot to broadening the shared one.
2. **Publish.** Merge the PR to `main`; note the image digest and artifact from the run.
3. **AWS.** In `platform`, set the module `ref=` in
   `terraform/aws/3scale-mgmt/pro-base-rosa/github-webhook-relay-prow/main.tf` to the immutable
   commit that produced the artifact, then follow that directory's README
   (`plan -out`, review, `apply`). Check the plan creates only relay resources (HTTP
   API, Lambda, two queues, secret metadata, two roles, log groups) and no OIDC provider.
4. **HMAC value.** No manual step: the platform root copies the existing Prow webhook secret
   from Vault (`kubernetes/pro-base/rosa/prow/github-tokens`, property `hmac`, the value
   hook already mounts) into Secrets Manager during the apply. GitHub keeps using it
   unchanged. The value ends up in the encrypted Terraform state bucket, like the other
   Vault-to-AWS copies.
5. **Activation PR in test-infra** (not part of the first PR, because the digest, queue URL
   and role ARN do not exist before steps 2-3):
   - add `github-webhook-relay` to `resources` in `manifests/prow/kustomization.yaml`;
   - add an `images:` entry for `quay.io/3scale-sre/github-webhook-relay` with the digest;
   - set `queue-url`, `role-arn` and `aws-region` in the `configMapGenerator` of
     `manifests/prow/github-webhook-relay/kustomization.yaml` from the Terraform outputs
     `queue_url`, `forwarder_role_arn`. The generated name carries a content hash, so a later
     change of a value rolls the pod (the forwarder reads these once, at start).
   Review, merge; the existing Argo CD `prow` application syncs it.
6. **Required checks.** After the workflows have reported on a PR, add the exact job names
   to `tide.context_options` for `3scale-sre/test-infra` in
   `manifests/prow/common/configmaps/config.yaml` (a separate PR; do not require checks
   before they exist). Keep OWNERS and branch protection as they are.

## 4. Verify before touching the webhook

All of these use throwaway fixtures. **Never replay a real command payload** from a PR.

**a. Forwarder has AWS access (no static keys).**

```sh
oc -n prow rollout status deploy/github-webhook-relay
oc -n prow logs deploy/github-webhook-relay | tail      # "started", no receive errors
```

A persistent `receive failed` line names the cause: `AccessDenied` (role policy),
`InvalidIdentityToken`/`No OpenIDConnect provider` (provider client-ID/audience
registration for `sts.amazonaws.com`, or issuer mismatch), `open …/token: permission
denied` (projected token not readable under the pod's UID). Fix before continuing.

**b. Hook enforces the HMAC** (through the internal Service; a mounted file alone proves
nothing). `ping` is harmless to Prow.

```sh
oc -n prow port-forward svc/hook 18888:8888 &
body='{"zen":"relay verification","hook_id":0}'
secret="$(oc -n prow get secret github-tokens -o jsonpath='{.data.hmac}' | base64 -d)"
sig="sha256=$(printf '%s' "$body" | openssl dgst -sha256 -hmac "$secret" | awk '{print $NF}')"
curl -s -o /dev/null -w 'valid:   %{http_code}\n' -X POST http://127.0.0.1:18888/hook \
  -H 'Content-Type: application/json' -H 'X-GitHub-Event: ping' -H 'X-GitHub-Delivery: manual-1' \
  -H "X-Hub-Signature-256: $sig" --data-binary "$body"
curl -s -o /dev/null -w 'invalid: %{http_code}\n' -X POST http://127.0.0.1:18888/hook \
  -H 'Content-Type: application/json' -H 'X-GitHub-Event: ping' -H 'X-GitHub-Delivery: manual-2' \
  -H 'X-Hub-Signature-256: sha256=00' --data-binary "$body"
unset secret; kill %1
```

Expect `valid: 200`, `invalid: 403`. (The secret is only held in a shell variable; do not
`echo` it or enable `set -x`.)

**c. Edge authentication.** Repeat the same signing against the API endpoint
(`terraform output -raw endpoint_url`, with the secret read from Secrets Manager the same
way). Expected: valid + `X-GitHub-Event: ping` → `200 pong` (not queued); wrong signature →
`401`; missing signature → `401`; `Content-Type: text/plain` → `415`.

**d. Full path to a capture endpoint, not to Prow.** Temporarily point the forwarder at a
private capture endpoint (a throwaway pod that logs the request, with `HOOK_URL`
overridden on the live Deployment or a scratch copy; revert it before the cutover).
Send a signed non-`ping` fixture to the API URL (with unusual
whitespace, `\r\n`, Unicode, escaped quotes) and check the captured bytes and
`X-Hub-Signature-256` verify against the same HMAC. Then exercise a `500` answer (retry
visible in logs, `receive_count` rising) and a poison message (answer `500` for five
receives → message in the DLQ). Remove the override afterwards and make sure the forwarder
points at `http://hook.prow.svc:8888/hook`.

## 5. Cutover

Direct, organization-wide, no second active webhook, no per-repository subscription.
Requires someone with `admin:org_hook` (the day-to-day token lacks it).

1. Record the existing org webhook: payload URL (currently the
   `https://prow-hook.mgmt.3sca.net/hook` ingress), content type, SSL verification,
   events (all), active flag. Do not change the secret.
2. Edit that webhook: payload URL → `endpoint_url` output; leave secret, content type
   `application/json`, SSL verification and all-events subscription as they are. Use the
   *Recent deliveries* tab: the `ping` redelivery must show `200`.
3. Smoke on a **disposable** `saas-operator` PR: `/hold`, `/hold cancel`, `/lgtm`/`/approve`
   by an authorized user, a new commit pushed (labels reset), a review. Expect the usual
   Prow labels/comments and Tide behaviour. Do not use a release/production promotion to
   test transport.
4. Check *Recent deliveries* for **other repositories** in the organization (they now all
   flow through the relay) and look for non-2xx.
5. The old public ingress and its blackbox probe were retired after the relay was accepted
   (see the end of section 6). Tekton's `3scale-saas` webhook is covered in section 8.

Observation checklist (record measured results): ordinary forwarder rollout (`oc rollout
restart`), recovery of queued deliveries after a short consumer interruption (queue drains,
nothing in the DLQ), Lambda error/throttle and queue-age/DLQ signals in CloudWatch.

## 6. Rollback

The old direct path (`https://prow-hook.mgmt.3sca.net/hook`, ingress `prow-hook` and its probe)
has been retired, so there is no URL to flip back to. To go back to direct delivery:

1. Revert the PR that removed `manifests/prow/common/ingresses/prow-hook.yaml` and
   `probes/probe-hook.yaml`; Argo recreates the ingress, cert-manager reissues the certificate
   and external-dns the record. Wait until `https://prow-hook.mgmt.3sca.net/hook` answers.
2. Edit the org webhook to that URL, same secret and events.
3. Stop the forwarder: `oc -n prow scale deploy/github-webhook-relay --replicas=0`
   (revert the activation PR afterwards or Argo will undo the scale).
4. Leave the queues alone. **Do not drain or replay the backlog** into Prow after
   restoring direct delivery; stale events may be wrong now. Inspect it only to decide on
   a deliberate replay.

No Terraform apply or rebuild is needed. GitHub does not retry failed deliveries
automatically: redeliver from *Recent deliveries* (or `gh api -X POST
orgs/3scale-sre/hooks/<id>/deliveries/<delivery_id>/attempts`) or repeat the trigger
(for example `/retest`, a new push).

The old Prow public ingress/probe (`manifests/prow/common/ingresses/prow-hook.yaml`,
`probes/probe-hook.yaml`) were removed once the relay was accepted. The Tekton ingress was
retired the same way (section 8), so no public ingress remains for either webhook.

## 7. Day-2

**Image update (Go/dependency/base fix).** Merge to `main` → new `sha-<12>` image →
reviewed PR bumping the `images:` digest in `manifests/prow/kustomization.yaml` → Argo
sync (one replica, `Recreate`; messages wait in SQS during the restart).

**Lambda update.** Merge to `main` → download the run's `lambda-<12>` artifact → in
`platform` bump the module `ref=` to that commit → `plan -out` / `apply` per the platform
README. AWS patches the `provided.al2023` OS (runtime update mode `Auto`), but not the compiled Go binary
or its dependencies: a Go/library security fix needs the new ZIP and a manual apply.

**Secret rotation.** Update the secret in Vault (hook, or the Tekton interceptor, picks it up
through the ExternalSecret, ~1 min), then copy it to Secrets Manager with `make plan` /
`make apply` in the matching platform root (`github-webhook-relay-prow` or `-tekton`; the
copy is written only by Terraform, and the Lambda then reads it on every request), then update
the GitHub webhook secret. There is a short window where one side has the new value;
deliveries signed with the old one fail authentication (`401`) and are not retried by
GitHub, and anything queued then keeps its old signature and is rejected by the receiver.
Pick a quiet moment and redeliver what failed. The full procedure is in
`3scale-sre/platform` `docs/credential-rotation/github-webhooks.md`.

**Where to look.**

- Lambda logs: CloudWatch group `/aws/lambda/<name>-ingress` (JSON: `result`, `status`,
  `delivery`, `event`, `repository`). API access log: `/aws/vendedlogs/apigateway/<name>`.
- Forwarder: `oc -n prow logs deploy/github-webhook-relay` (`result`: `delivered`,
  `hook_rejected`, `hook_unreachable`, `decode_error`, `delete_error`, `receive_error`).
- Queue age and DLQ depth: SQS `ApproximateAgeOfOldestMessage`,
  `ApproximateNumberOfMessagesVisible` on the DLQ; Lambda `Errors`, `Throttles`; API
  `4xx/5xx`. The `pro-base` CloudWatch exporter (`3scale-sre/platform`, prometheus-exporter
  overlay) exports the Lambda, API and queue series of both relays, and the low-urgency
  warnings `GitHubWebhookRelayIngressErrors`, `GitHubWebhookRelayQueueStalled` and
  `GitHubWebhookRelayDeadLetters` fire for either of them (the alert labels name the
  function, API or queue).

**DLQ.** A message lands there after 5 failed receives. Retention is 14 days. Typical
causes: hook down for more than about 5 minutes (60 s visibility × 5 receives), hook
rejecting the delivery (check the `status` in forwarder logs), or an undecodable message.
Inspect from the SQS console or `aws sqs receive-message` (payload is the envelope; the body
is base64 of the original webhook; it contains repository data, handle accordingly).
Redrive to the source queue (console *Start DLQ redrive*) only after the cause is fixed and
only for events that are still meaningful; otherwise discard.

**Oversized or lost deliveries.** The edge rejects bodies over 512 KiB with `413` (GitHub
supports larger). Over-cap events, ingress `5xx`s and deliveries while the relay was down
are not retried by GitHub: redeliver from the webhook's *Recent deliveries* or repeat the
trigger.

**Hook outage longer than ~5 minutes.** Messages that exhausted their receives are in the
DLQ, not lost; decide per event whether to redrive.

## 8. Tekton instance

A second, independent instance of the same code and module carries the `3scale-saas`
repository webhook (`pull_request` events only, `application/json`) to the Tekton
EventListener `tkn-gh-webhook` in `3scale-pipelines` on `pro-base-rosa`. Nothing is shared
with the Prow instance except the code, the image and the cluster's OIDC provider: own API,
Lambda, queue and DLQ, secret, IAM role and forwarder, so a failure or change on one side
does not reach the other.

| Part | Where |
|---|---|
| AWS deployment (calling root, state, own module `ref=`) | `3scale-sre/platform` `terraform/aws/3scale-mgmt/pro-base-rosa/github-webhook-relay-tekton/` |
| Forwarder workload (own image pin) | `3scale-sre/3scale-saas` `manifests/3scale-pipelines/overlays/pro-base/rosa/github-webhook-relay/` |
| Listener it feeds | `3scale-saas` `manifests/3scale-pipelines/overlays/pro-base/rosa/eventlisteners/tkn-gh-webhook.yaml` |

Differences from the Prow instance:

- Route `POST /webhooks/tekton`; resources are named `pro-base-tekton-github-webhook-relay*`.
- The forwarder runs in `3scale-pipelines` (identity
  `system:serviceaccount:3scale-pipelines:github-webhook-relay`) with
  `HOOK_URL=http://el-tkn-gh-webhook.3scale-pipelines.svc.cluster.local:8080`. The listener
  serves `/`; the `/hooks` prefix existed only on the public ingress.
- The HMAC is the one the listener's `github` interceptor already uses (Vault
  `kubernetes/pro-base/rosa/3scale-saas/github/tekton-webhook`, property `secretToken`); the platform root copies it into Secrets
  Manager.
- No filtering at the edge: every `pull_request` delivery of the repository is queued, and the
  listener's interceptors (`github`, then the `cel` filter on repository labels and
  `action == labeled`) keep deciding what starts a PipelineRun. The listener answers `202` to
  every delivery, including ones its interceptors reject, so the forwarder always acknowledges
  and a rejection never reaches the DLQ.
- Replays are harmless: the promotion pipeline is a no-op when a promotion pull request
  already exists.

**Verify before touching the webhook** (throwaway fixtures only, never a real `ok-to-prod`
payload): section 4 steps a, c and d apply with these substitutions: Deployment
`github-webhook-relay` in `3scale-pipelines`, the Tekton secret, the Tekton endpoint, and, for
b, `oc -n 3scale-pipelines port-forward svc/el-tkn-gh-webhook 18080:8080` (the listener has no
`/hook`; the signature header is `X-Hub-Signature-256` over the body, the interceptor ignores
`X-Hub-Signature` alone). The listener's HTTP status says nothing about acceptance: read the
outcome of each delivery in `oc -n openshift-pipelines logs deploy/tekton-triggers-core-interceptors`
(`Continue:true` for the `github` interceptor, then the CEL `FailedPrecondition` for a filtered
event; `payload signature check failed` / `no X-Hub-Signature-256 header set` for a rejected one).
Rejections are therefore invisible in the forwarder log and the DLQ.

**Cutover.** Edit the existing repository webhook of `3scale-sre/3scale-saas` (payload URL
only; secret, `application/json`, SSL verification and the `pull_request` subscription stay).
Record the original URL first (`https://tkn-gh-webhook.mgmt.3sca.net/hooks`). The repository
webhook can be edited with the repository-scoped token; no organization hook permission is
needed. Check *Recent deliveries*, then run a controlled label test on a disposable pull
request; never use a real production promotion to test transport.

**Rollback.** The public ingress `tkn-gh-webhook` has been retired, so there is no URL to flip
back to. Revert the PR that removed `manifests/3scale-pipelines/overlays/pro-base/rosa/ingresses/`
in `3scale-saas`, wait for the ingress and certificate, edit the webhook back to
`https://tkn-gh-webhook.mgmt.3sca.net/hooks`, and optionally scale the forwarder to 0 through its
manifest. Do not replay the queue into the listener afterwards.

**Day-2.** An image bump is two reviewed PRs: the digest pin in `3scale-saas` for Tekton and
in `manifests/prow/kustomization.yaml` for Prow. A Lambda change is two `ref=` bumps and two
applies, one per platform root.

## 9. Known limits (by design)

At-least-once, unordered delivery; duplicates and reordering are possible. No
deduplication, no compression, no S3 overflow, no repository/event routing, single
forwarder replica. SQS `202` is not Prow completion. A broken edge means GitHub shows a
failed delivery and nothing retries it. Keep Tide/OWNERS checks in place; this transport
is not a correctness mechanism for merge authorization.
