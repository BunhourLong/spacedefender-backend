#!/usr/bin/env bash
set -euo pipefail

cd "$(dirname "$0")/.."
image=$(docker build --quiet .)
container=$(docker run --detach --read-only --cap-drop ALL --security-opt no-new-privileges \
  --publish 127.0.0.1::8080 "$image")
cleanup() {
  if [[ $? != 0 ]]; then docker logs "$container" >&2; fi
  docker rm --force "$container" >/dev/null
}
trap cleanup EXIT

address=$(docker port "$container" 8080/tcp)
status=$(curl --silent --show-error --retry 10 --retry-all-errors --retry-delay 1 \
  --max-time 2 --retry-max-time 15 --output /dev/null --write-out '%{http_code}' "http://$address/healthz")
if [[ "$status" != 204 ]]; then
  echo "Expected HTTP 204 from /healthz, got $status" >&2
  exit 1
fi
echo "Docker test server passed GET /healthz (204)."
