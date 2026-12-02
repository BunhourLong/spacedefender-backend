#!/usr/bin/env bash
set -euo pipefail

cd "$(dirname "$0")/.."
image=$(docker build --quiet .)
container=$(docker run --detach --read-only --cap-drop ALL --security-opt no-new-privileges \
  --publish 127.0.0.1::8443/tcp --publish 127.0.0.1::8443/udp "$image")
cleanup() {
  if [[ $? != 0 ]]; then docker logs "$container" >&2; fi
  docker rm --force "$container" >/dev/null
}
trap cleanup EXIT

https=$(docker port "$container" 8443/tcp)
udp=$(docker port "$container" 8443/udp)
# The server makes a fresh self-signed certificate each start. curl skips trust here;
# the UDP probe pins the certificate hash exactly as browsers do.
api() { curl --silent --show-error --insecure --max-time 5 "$@"; }
field() { sed -n "s/.*\"$1\":\"\{0,1\}\([^\",}]*\).*/\1/p"; }

status=$(api --retry 10 --retry-all-errors --retry-delay 1 --retry-max-time 15 \
  --output /dev/null --write-out '%{http_code}' "https://$https/healthz")
if [[ "$status" != 204 ]]; then
  echo "Expected HTTP 204 from /healthz, got $status" >&2
  exit 1
fi

created=$(api --request POST "https://$https/api/rooms")
room=$(field room <<<"$created")
token=$(field token <<<"$created")
hash=$(field certHash <<<"$created")
if [[ ! "$room" =~ ^[A-HJ-NP-Z2-9]{6}$ || -z "$token" || -z "$hash" ]]; then
  echo "Create room returned: $created" >&2
  exit 1
fi
joined=$(api --request POST --data '{}' "https://$https/api/rooms/$room/join")
if [[ "$(field seat <<<"$joined")" != 1 ]]; then
  echo "Join room $room returned: $joined" >&2
  exit 1
fi
unknown=$(api --request POST --data '{}' --output /dev/null --write-out '%{http_code}' "https://$https/api/rooms/ZZZZZZ/join")
if [[ "$unknown" != 404 ]]; then
  echo "Expected HTTP 404 for an unknown room, got $unknown" >&2
  exit 1
fi
echo "Docker test server passed GET /healthz (204), created room $room and seated a guest; unknown rooms return 404."

# UDP gameplay: dial the published UDP port with WebTransport over QUIC, start the
# run as host, walk forward with input datagrams until a snapshot confirms it, then fire.
# Linux shares the host network; Docker Desktop reaches the host's loopback by name.
if docker info --format '{{.OperatingSystem}}' | grep -q 'Docker Desktop'; then
  network=(--add-host host.docker.internal:host-gateway)
  target="host.docker.internal:${udp##*:}"
else
  network=(--network host)
  target=$udp
fi
docker run --rm "${network[@]}" --read-only --cap-drop ALL --security-opt no-new-privileges \
  --entrypoint /app/server "$image" probe "https://$target" "$room" "$token" "$hash"
