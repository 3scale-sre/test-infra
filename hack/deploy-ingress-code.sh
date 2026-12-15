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

: "${FUNCTION:?FUNCTION is required}"
: "${ROLE:?ROLE is required}"
: "${AWS_REGION:?AWS_REGION is required}"

zip=github-webhook-relay/dist/bootstrap.zip
build=github-webhook-relay/dist/build.json
test -f "${zip}" || { echo "missing ${zip}" >&2; exit 1; }
want=$(sed -n 's/.*"sha256_base64": "\(.*\)".*/\1/p' "${build}")
test -n "${want}" || { echo "could not read the artifact hash from ${build}" >&2; exit 1; }

token=$(curl -sS -H "Authorization: bearer ${ACTIONS_ID_TOKEN_REQUEST_TOKEN}" \
  "${ACTIONS_ID_TOKEN_REQUEST_URL}&audience=sts.amazonaws.com" | jq -r .value)
creds=$(aws sts assume-role-with-web-identity --role-arn "${ROLE}" \
  --role-session-name "relay-${GITHUB_RUN_ID}" --web-identity-token "${token}" \
  --duration-seconds 900 --query Credentials --output json)
export AWS_ACCESS_KEY_ID AWS_SECRET_ACCESS_KEY AWS_SESSION_TOKEN
AWS_ACCESS_KEY_ID=$(jq -r .AccessKeyId <<<"${creds}")
AWS_SECRET_ACCESS_KEY=$(jq -r .SecretAccessKey <<<"${creds}")
AWS_SESSION_TOKEN=$(jq -r .SessionToken <<<"${creds}")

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
