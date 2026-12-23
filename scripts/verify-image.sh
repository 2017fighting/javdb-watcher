#!/usr/bin/env bash
# Build the javdb-watcher image and verify the release contract:
#   - linux/amd64 image with an alpine base and the single binary
#   - the running process is non-root
#   - /metrics is scrapeable on 9108 with all 13 jw_ metric families
#
# Requires docker, openssl, curl, python3 (host) and network access to pull the
# golang/alpine/python/postgres base images. Used by the release workflow and
# runnable locally via `make verify-image`.
set -euo pipefail

repo_root="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
image="${IMAGE:-javdb-watcher:verify}"
prefix="jw-verify-$$"
net="${prefix}-net"
pg="${prefix}-pg"
mock="${prefix}-mock"
app="${prefix}-app"
tmp="$(mktemp -d)"

cleanup() {
  docker rm -f "$app" "$mock" "$pg" >/dev/null 2>&1 || true
  docker network rm "$net" >/dev/null 2>&1 || true
  rm -rf "$tmp"
}
trap cleanup EXIT

fail() {
  echo "verify-image: $*" >&2
  exit 1
}

command -v docker >/dev/null 2>&1 || fail "docker is required"
command -v openssl >/dev/null 2>&1 || fail "openssl is required"
command -v curl >/dev/null 2>&1 || fail "curl is required"
command -v python3 >/dev/null 2>&1 || fail "python3 is required"

echo "==> building $image for linux/amd64"
docker build --platform linux/amd64 -t "$image" "$repo_root"

echo "==> checking image platform and alpine base"
arch="$(docker image inspect -f '{{.Architecture}}' "$image")"
[ "$arch" = "amd64" ] || fail "image architecture is $arch, want amd64"
alpine_release="$(docker run --rm --entrypoint /bin/sh "$image" -c 'cat /etc/alpine-release')"
[ -n "$alpine_release" ] || fail "image is not alpine-based"
docker run --rm --entrypoint /bin/sh "$image" -c 'test -x /usr/local/bin/javdb-watcher'

echo "==> checking the image runs as a non-root user"
uid="$(docker run --rm --entrypoint /bin/sh "$image" -c 'id -u')"
[ "$uid" != "0" ] || fail "image user is root (uid 0)"

mkdir -p "$tmp/certs"
openssl req -x509 -newkey rsa:2048 -nodes -days 1 \
  -keyout "$tmp/certs/ca.key" -out "$tmp/certs/ca.crt" \
  -subj "/CN=javdb-watcher verify CA" >/dev/null 2>&1
openssl req -newkey rsa:2048 -nodes \
  -keyout "$tmp/certs/server.key" -out "$tmp/certs/server.csr" \
  -subj "/CN=jdforrepam.com" >/dev/null 2>&1
printf 'subjectAltName=DNS:jdforrepam.com\nextendedKeyUsage=serverAuth\n' > "$tmp/certs/ext.cnf"
openssl x509 -req -in "$tmp/certs/server.csr" \
  -CA "$tmp/certs/ca.crt" -CAkey "$tmp/certs/ca.key" -CAcreateserial \
  -out "$tmp/certs/server.crt" -days 1 -extfile "$tmp/certs/ext.cnf" >/dev/null 2>&1
chmod 755 "$tmp" "$tmp/certs"
chmod 644 "$tmp/certs/ca.crt" "$tmp/certs/server.crt" "$tmp/certs/server.csr" "$tmp/certs/ext.cnf"
chmod 600 "$tmp/certs/ca.key" "$tmp/certs/server.key"

echo "==> starting Postgres and mock JavDB/qBittorrent"
docker network create "$net" >/dev/null
docker run -d --name "$pg" --network "$net" --network-alias postgres \
  -e POSTGRES_USER=postgres -e POSTGRES_PASSWORD=verify -e POSTGRES_DB=app \
  postgres:18-alpine >/dev/null

pg_ready=0
for _ in $(seq 1 60); do
  if docker exec "$pg" pg_isready -U postgres -d app >/dev/null 2>&1; then
    pg_ready=1
    break
  fi
  sleep 1
done
[ "$pg_ready" -eq 1 ] || { docker logs "$pg" >&2 || true; fail "Postgres did not become ready"; }

docker run -d --name "$mock" --network "$net" \
  -v "$tmp/certs:/certs:ro" \
  -v "$repo_root/scripts/verify-upstream.py:/verify-upstream.py:ro" \
  python:3.12-alpine python3 /verify-upstream.py \
  --cert /certs/server.crt --key /certs/server.key >/dev/null
mock_ip="$(docker inspect -f '{{range .NetworkSettings.Networks}}{{.IPAddress}}{{end}}' "$mock")"
[ -n "$mock_ip" ] || fail "mock upstream container has no IP"

mock_ready=0
for _ in $(seq 1 60); do
  if [ "$(docker inspect -f '{{.State.Running}}' "$mock" 2>/dev/null || echo false)" != "true" ]; then
    docker logs "$mock" >&2 || true
    fail "mock upstream container exited before listening"
  fi
  if docker exec "$mock" python3 -c '
import socket, sys
for port in (443, 8082):
    try:
        socket.create_connection(("127.0.0.1", port), 0.5).close()
    except OSError:
        sys.exit(1)
' >/dev/null 2>&1; then
    mock_ready=1
    break
  fi
  sleep 1
done
[ "$mock_ready" -eq 1 ] || { docker logs "$mock" >&2 || true; fail "mock upstream did not start listening"; }

cat > "$tmp/config.yaml" <<EOF
javdb:
  list_id: k4EVE4
qbt:
  url: http://${mock_ip}:8082
loop:
  poll: 0
  subscription: 0
EOF
chmod 644 "$tmp/config.yaml"

echo "==> starting javdb-watcher and scraping /metrics on 9108"
docker run -d --name "$app" --network "$net" \
  --add-host "jdforrepam.com:${mock_ip}" \
  -p 127.0.0.1::9108 \
  -v "$tmp/config.yaml:/etc/javdb-watcher/config.yaml:ro" \
  -v "$tmp/certs/ca.crt:/mock-ca.crt:ro" \
  -e SSL_CERT_FILE=/mock-ca.crt \
  -e JW_JAVDB_TOKEN=verify-token \
  -e "JW_DATABASE_URL=postgres://postgres:verify@postgres:5432/app?sslmode=disable" \
  "$image" >/dev/null

host_port=""
ready=0
for _ in $(seq 1 60); do
  if [ "$(docker inspect -f '{{.State.Running}}' "$app" 2>/dev/null || echo false)" != "true" ]; then
    docker logs "$app" >&2 || true
    fail "container exited before serving /metrics"
  fi
  if [ -z "$host_port" ]; then
    host_port="$(docker port "$app" 9108/tcp 2>/dev/null | head -1 | sed 's/.*://' || true)"
  fi
  if [ -n "$host_port" ] && curl -fsS "http://127.0.0.1:${host_port}/metrics" -o "$tmp/metrics.txt" 2>/dev/null; then
    ready=1
    break
  fi
  sleep 1
done
[ -n "$host_port" ] || { docker logs "$app" >&2 || true; fail "no published port for 9108/tcp"; }
if [ "$ready" -ne 1 ]; then
  docker logs "$app" >&2 || true
  fail "/metrics did not become scrapeable on 9108"
fi

for metric in \
  jw_mteam_configured \
  jw_loop_last_success_timestamp_seconds \
  jw_loop_iterations_total \
  jw_paused \
  jw_dry_run \
  jw_upstream_requests_total \
  jw_add_pending_count \
  jw_add_pending_oldest_age_seconds \
  jw_handoffs_total \
  jw_skipped_total \
  jw_screen_vocabulary_ok \
  jw_list_items_waiting_for_magnet \
  jw_list_removals_pending; do
  grep -q "^# HELP ${metric} " "$tmp/metrics.txt" || fail "/metrics missing ${metric}"
done

running_uid="$(docker exec "$app" id -u)"
[ "$running_uid" != "0" ] || fail "container process runs as root"
pid1_uid="$(docker exec "$app" awk '/^Uid:/ {print $2}' /proc/1/status)"
[ "$pid1_uid" != "0" ] || fail "PID 1 runs as root"

echo "verify-image: OK (alpine, linux/amd64, uid ${pid1_uid}, /metrics on 9108)"
