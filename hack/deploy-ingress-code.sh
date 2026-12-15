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
# This script handles temporary AWS credentials in a public repository, so no credential is
# ever written to the log stream: the STS credentials go to a 0700 file that the AWS CLI reads
# (AWS_SHARED_CREDENTIALS_FILE) and are never placed in a command line, an environment
# variable a child could dump, or a `::add-mask::` command. The OIDC token stays in a shell
# variable and is only passed to `aws sts`.
set +x

cred_dir=$(mktemp -d "${RUNNER_TEMP:-/tmp}/relay-creds.XXXXXX")
chmod 700 "${cred_dir}"
cred_file="${cred_dir}/credentials"
# Remove the credentials even when the script fails.
trap 'rm -rf "${cred_dir}"' EXIT
export AWS_SHARED_CREDENTIALS_FILE="${cred_file}"
export AWS_CONFIG_FILE=/dev/null

: "${FUNCTION:?FUNCTION is required}"
: "${AWS_REGION:?AWS_REGION is required}"
if [ -z "${ROLE:-}" ]; then
	# The secret exists only after the owning platform root has applied the module that
	# creates the deploy role; until then Terraform owns the ingress code.
	echo "${FUNCTION}: no deploy role configured; skipping"
	exit 0
fi

zip=github-webhook-relay/dist/bootstrap.zip
build=github-webhook-relay/dist/build.json
test -f "${zip}" || { echo "missing ${zip}" >&2; exit 1; }
want=$(sed -n 's/.*"sha256_base64": "\(.*\)".*/\1/p' "${build}")
test -n "${want}" || { echo "could not read the artifact hash from ${build}" >&2; exit 1; }

token=$(curl -fsS --retry 3 -H "Authorization: bearer ${ACTIONS_ID_TOKEN_REQUEST_TOKEN}" \
  "${ACTIONS_ID_TOKEN_REQUEST_URL}&audience=sts.amazonaws.com" 2>/dev/null | jq -r .value) \
  || { echo "could not obtain a GitHub OIDC token" >&2; exit 1; }
test -n "${token}" && [ "${token}" != "null" ] || { echo "empty GitHub OIDC token" >&2; exit 1; }

# `--query Credentials` yields the credentials object itself, not an object wrapping it.
creds=$(aws sts assume-role-with-web-identity --role-arn "${ROLE}" \
  --role-session-name "relay-${GITHUB_RUN_ID}" --web-identity-token "${token}" \
  --duration-seconds 900 --query Credentials --output json) \
  || { echo "could not assume ${ROLE}" >&2; exit 1; }
unset token
# Written with umask 077 into the 0700 directory, then only referenced by path.
(
	umask 077
	jq -r '"[default]\naws_access_key_id = \(.AccessKeyId)\naws_secret_access_key = \(.SecretAccessKey)\naws_session_token = \(.SessionToken)\n"' \
		<<<"${creds}" > "${cred_file}"
)
unset creds
# Fail here rather than sending an incomplete identity to the API.
if grep -qE '= (null)?$' "${cred_file}"; then
	echo "assumed-role credentials are incomplete" >&2
	exit 1
fi
echo "${FUNCTION}: assuming $(aws sts get-caller-identity --query Arn --output text) in ${AWS_REGION}"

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
