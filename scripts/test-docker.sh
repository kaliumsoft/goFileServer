#!/usr/bin/env bash
set -euo pipefail

image="${1:-kaliumstorage:test}"
container="kaliumstorage-smoke-$$-$RANDOM"
volume="$container-data"
password="docker-smoke-password"

cleanup() {
    docker logs "$container" 2>/dev/null || true
    docker rm --force "$container" >/dev/null 2>&1 || true
    docker volume rm "$volume" >/dev/null 2>&1 || true
}
trap cleanup EXIT

start_server() {
    docker run --detach --name "$container" \
        --read-only --tmpfs /tmp:rw,noexec,nosuid,size=64m \
        --publish 127.0.0.1::8080 \
        --volume "$volume:/data" \
        --env KALIUMSTORAGE_BASE_URL=http://localhost \
        --env KALIUMSTORAGE_ADMIN_USER=admin \
        --env "KALIUMSTORAGE_ADMIN_PASSWORD=$password" "$image" >/dev/null
    url="http://$(docker port "$container" 8080/tcp)"
    curl --fail --silent --show-error --retry 20 --retry-all-errors --retry-delay 1 \
        --connect-timeout 2 --max-time 2 --retry-max-time 30 \
        "$url/status.php"
}

start_server
curl --fail --silent --show-error --user "admin:$password" \
    --request PUT --data-binary 'docker smoke test' \
    "$url/remote.php/dav/files/admin/smoke.txt"
docker exec "$container" /usr/local/bin/kaliumstorage user list
docker stop --time 35 "$container" >/dev/null
docker rm "$container" >/dev/null
start_server
actual=$(curl --fail --silent --show-error --user "admin:$password" \
    "$url/remote.php/dav/files/admin/smoke.txt")
test "$actual" = 'docker smoke test'
