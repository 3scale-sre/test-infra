# 3scale SRE GitHub Workflow and Testing Infrastructure

This repository contains tools and configuration files for the testing and automation needs of the 3scale project.

[prow.mgmt.3sca.net](https://prow.mgmt.3sca.net/)

## Prow cluster access

The controller manager uses its in-cluster `prow-controller-manager` ServiceAccount
and automatically renewed projected token. Existing namespace-scoped RBAC grants
access to ProwJobs in `prow` and test Pods in `prow-test-pods`. Current jobs use the
`default` cluster; no external build-cluster kubeconfig or static API token is needed.

Removing obsolete ExternalSecret declarations does not revoke their credentials.
Argo CD does not automatically prune this application's resources: after verifying
the controller rollout and a fresh successful ProwJob, explicitly retire unused
ExternalSecrets and generated Secrets, revoke historical tokens at their issuer,
and retire their stored copies under separately approved operational scope.

## Operator generated-source checks

Tide requires the shared `generated / check` context for `marin3r`,
`saas-operator` and `prometheus-exporter-operator`, alongside their lint, unit and
e2e checks. The consumers pin the read-only reusable workflow in
`3scale-sre/release-workflows`; its failure artifact contains a repair patch, not an
automatic commit.

`release-workflows` is a tooling repository and requires only its own checks
(`behavior`, `image-publication`).

Roll out the consumer workflows and confirm that exact check name on their PRs
before deploying the Tide requirement. Older open PRs may need rebasing or
refreshing to emit the new check. The required contexts are configured in
`manifests/prow/common/configmaps/config.yaml`.

## Automated merge policies

Besides the default `lgtm` + `approved` query, `manifests/prow/common/configmaps/config.yaml`
has label-driven Tide queries for pull requests opened by `3scale-robot` (always blocked by
`needs-rebase`, `do-not-merge/hold`, `do-not-merge/work-in-progress` and
`do-not-merge/invalid-owners-file`): `automated/base-image-bump`, `automated/release` and
`automated/stg-promotion` (`3scale-sre/3scale-saas`, base `main`).

### aws-cvpn-pki-manager pro-base image pin

A pull request merges without human approval only when all of these hold:

- repository `3scale-sre/platform`, base branch `main`, author `3scale-robot`;
- label `automated/pro-base-promotion` (created by label_sync);
- the required check `acpm-pin-only` passed. It fails when a PR from `deploy/pro-base/acpm`
  or labeled `automated/pro-base-promotion` changes any path other than
  `manifests/overlays/pro-base/acpm/image.json`, so the label alone never merges a PR;
- every other check reported on the PR passed (`skip-unknown-contexts` is the default `false`).

pro-base is not customer-facing; rollback is the mitigation. `pro-saas` and the rest of
`3scale-saas` are not covered and keep requiring human approval. `acpm-pin-only` is a
per-repository requirement, so the platform workflow must run on every pull request
(no path filter). `aws-cvpn-pki-manager` itself keeps the `lgtm` + `approved` query and now
lists `test` and `build` as required contexts.

Merging this configuration does not reload the running Tide; the ConfigMap has to be
rolled out and Tide restarted or reloaded.

## Upstream Prow releases

`manifests/prow/kustomization.yaml` pins nine upstream components (`crier`, `deck`, `ghproxy`, `hook`,
`horologium`, `prow-controller-manager`, `sinker`, `status-reconciler`, `tide`) from
`us-docker.pkg.dev/k8s-infra-prow/images`, each by tag and digest. They run as one suite and move together.
The `prow-upstream-bump` workflow (Mondays 05:41 UTC, or `workflow_dispatch`) picks the newest
`v<date>-<sha>` build that exists for every component (suite and utility images) and keeps one pull request,
branch `automated/prow-upstream-bump`, current until it merges. Details and the limits of what it covers are in
[`hack/prow-upstream-bump/prow_upstream_bump.py`](hack/prow-upstream-bump/prow_upstream_bump.py).

- The pull request is authored by `3scale-robot` with `BUMP_TOKEN` and labelled `automated/pipeline-image-bump`,
  so Tide merges it unattended once the required checks pass (`/hold` stops it). Acceptance is the stack healthy
  after Argo CD syncs `prow` (its body lists the checks). Rollback is a revert pull request, merged with admin
  rights if Tide is down.
- The same pull request moves the decoration utility images (`clonerefs`, `entrypoint`, `initupload`, `sidecar`
  in `manifests/prow/common/configmaps/config.yaml`) to the suite's build tag in the same registry (upstream's
  own starter configmaps lag behind), and `label_sync` in `manifests/prow/label-sync/task.yaml` to the newest
  `gcr.io/k8s-staging-test-infra/label_sync` build, by digest. Upstream no longer builds `label_sync` with Prow;
  a staging registry is accepted because it only runs from a CronJob. ProwJobs are not used, so the vendored
  ProwJob CRD is not tracked.
- Dry run: `python3 hack/prow-upstream-bump/prow_upstream_bump.py --dry-run` (needs `skopeo` and `gh`).

## GitHub webhook relay

The organization-level Prow webhook can be delivered through an AWS-managed ingress
(API Gateway → Lambda → SQS) and an outbound-only forwarder in the `prow` namespace,
so the hook does not need a public inbound path. Code, image, Terraform module and the
operations guide (provisioning, cutover, rollback, DLQ handling) live in
[`github-webhook-relay/`](github-webhook-relay/README.md); the AWS deployment is
applied manually from `3scale-sre/platform`.
