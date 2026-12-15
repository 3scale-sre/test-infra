#!/bin/bash
# Deploy the ingress Lambda code through the role the Terraform module created for this
# repository. Two calls per run, one per forwarder root, each assuming its own role: a role
# can only touch its own function.
#
# Expects the bootstrap.zip built earlier in the same job and the function's CodeSha256 from
# the artifact (base64 SHA-256 of the ZIP bytes). A function already at that hash is skipped,
# and its sibling is still attempted — the two deployments are independent, and a partial
# update is repaired by re-running this job.
set -euo pipefail
# This script handles temporary AWS credentials in a public repository: never trace it, and
# register every credential with the runner's mask so an accidental echo in a later command
# cannot print it.
set +x
mask() {
	# The value is not echoed by the runner; it is added to the log's mask list.
	printf '::add-mask::%s\n' "$1" >&2
}

: "${FUNCTION:?FUNCTION is required}"
: "${ROLE:?ROLE is required}"
: "${AWS_REGION:?AWS_REGION is required}"

zip=github-webhook-relay/dist/bootstrap.zip
build=github-webhook-relay/dist/build.json
test -f "${zip}" || { echo "missing ${zip}" >&2; exit 1; }
want=$(sed -n 's/.*"sha256_base64": "\(.*\)".*/\1/p' "${build}")
test -n "${want}" || { echo "could not read the artifact hash from ${build}" >&2; exit 1; }

token=$(curl -fsS --retry 3 -H "Authorization: bearer ${ACTIONS_ID_TOKEN_REQUEST_TOKEN}" \
  "${ACTIONS_ID_TOKEN_REQUEST_URL}&audience=sts.amazonaws.com" 2>/dev/null | jq -r .value) \
  || { echo "could not obtain a GitHub OIDC token" >&2; exit 1; }
test -n "${token}" && [ "${token}" != "null" ] || { echo "empty GitHub OIDC token" >&2; exit 1; }
mask "${token}"

creds=$(aws sts assume-role-with-web-identity --role-arn "${ROLE}" \
  --role-session-name "relay-${GITHUB_RUN_ID}" --web-identity-token "${token}" \
  --duration-seconds 900 --query Credentials --output json) \
  || { echo "could not assume ${ROLE}" >&2; exit 1; }
AWS_ACCESS_KEY_ID=$(jq -r .AccessKeyId <<<"${creds}")
AWS_SECRET_ACCESS_KEY=$(jq -r .SecretAccessKey <<<"${creds}")
AWS_SESSION_TOKEN=$(jq -r .SessionToken <<<"${creds}")
mask "${AWS_ACCESS_KEY_ID}"
mask "${AWS_SECRET_ACCESS_KEY}"
mask "${AWS_SESSION_TOKEN}"
unset creds token
export AWS_ACCESS_KEY_ID AWS_SECRET_ACCESS_KEY AWS_SESSION_TOKEN

current=$(aws lambda get-function-configuration --function-name "${FUNCTION}" \
  --region "${AWS_REGION}" --query CodeSha256 --output text)
if [ "${current}" = "${want}" ]; then
  echo "${FUNCTION}: already at ${want}; nothing to do"
else
  echo "${FUNCTION}: ${current} -> ${want}"
  aws lambda update-function-code --function-name "${FUNCTION}" --region "${AWS_REGION}" \
    --zip-file "fileb://${zip}" >/dev/null
  aws lambda wait function-updated --function-name "${FUNCTION}" --region "${AWS_REGION}"
  got=$(aws lambda get-function-configuration --function-name "${FUNCTION}" \
    --region "${AWS_REGION}" --query CodeSha256 --output text)
  test "${got}" = "${want}" || { echo "${FUNCTION}: deployed ${got}, expected ${want}" >&2; exit 1; }
  echo "${FUNCTION}: deployed ${got}"
fi
{
  echo "- ${FUNCTION}: \`${want}\`"
} >> "${GITHUB_STEP_SUMMARY}"
