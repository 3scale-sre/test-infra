#!/bin/bash
# Gate a forwarder candidate before it is published.
#
# The image is `scratch` with a single binary, so the check proves the binary starts and
# validates its own configuration: with QUEUE_URL and HOOK_URL unset it must fail with the
# message the program emits, which means the Go binary runs and its startup path is intact.
# The architecture is asserted too: the forwarder is built GOARCH=amd64 and the Deployments
# that run it are scheduled on amd64 nodes.
set -euo pipefail

IMAGE=${IMAGE_REF:-${IMAGE:-}}
if [ -z "${IMAGE}" ]; then
	echo "IMAGE_REF (or IMAGE) is required" >&2
	exit 1
fi

echo "checking ${IMAGE}"
arch=$(docker image inspect --format '{{.Architecture}}' "${IMAGE}")
if [ "${arch}" != "amd64" ]; then
	echo "unexpected image architecture: ${arch}" >&2
	exit 1
fi

output=$(docker run --rm "${IMAGE}" 2>&1 || true)
if ! grep -q 'QUEUE_URL and HOOK_URL are required' <<<"${output}"; then
	echo "forwarder did not reach its configuration check:" >&2
	echo "${output}" >&2
	exit 1
fi
echo "forwarder starts and validates its configuration"
