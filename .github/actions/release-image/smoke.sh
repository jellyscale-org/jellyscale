#!/usr/bin/env bash
set -euo pipefail

# Smoke-test a published multi-architecture Jellyscale image index and report
# its compressed registry size (all checked platforms) plus local image size
# (linux/amd64). Starts a disposable Postgres container and runs the image's api
# role, checking GET /readyz and GET /api.

: "${IMAGE:?IMAGE is required}"
: "${DIGEST:?DIGEST is required}"
: "${POSTGRES:?POSTGRES is required}"
TAG="${TAG:-}"
CHECK_PLATFORMS="${CHECK_PLATFORMS:-linux/amd64,linux/arm64}"

if [[ ! "$DIGEST" =~ ^sha256:[0-9a-f]{64}$ ]]; then
  echo "::error::DIGEST must be sha256:<64 lowercase hex>, got '$DIGEST'" >&2
  exit 1
fi

run_id=$(head -c 8 /dev/urandom | od -An -tx1 | tr -d ' \n')
label="jellyscale.image-smoke=${run_id}"
net_name="jellyscale-smoke-${run_id}-net"
pg_name="jellyscale-smoke-${run_id}-pg"
api_name="jellyscale-smoke-${run_id}-api"
tmp_dir=$(mktemp -d)
chmod 0755 "$tmp_dir"

cleanup() {
  local ids
  ids=$(docker ps -aq --filter "label=${label}" 2>/dev/null || true)
  if [ -n "$ids" ]; then
    # shellcheck disable=SC2086
    docker rm -f -v $ids >/dev/null 2>&1 || true
  fi
  if docker network inspect "$net_name" >/dev/null 2>&1; then
    docker network rm "$net_name" >/dev/null 2>&1 || true
  fi
  rm -rf "$tmp_dir"
}
trap cleanup EXIT

dump_logs() {
  local name="$1"
  echo "--- logs: ${name} ---" >&2
  docker logs --tail 30 "$name" >&2 || true
}

format_size() {
  awk -v b="$1" 'BEGIN { printf "%.1f MiB (%d bytes)", b / 1048576, b }'
}

rand_secret() {
  head -c 32 /dev/urandom | base64 | tr '+/' '-_' | tr -d '=\n'
}

index_file="${tmp_dir}/index.json"
docker buildx imagetools inspect --raw "${IMAGE}@${DIGEST}" > "$index_file"
got_digest="sha256:$(sha256sum "$index_file" | awk '{print $1}')"
if [ "$got_digest" != "$DIGEST" ]; then
  echo "::error::registry index for ${IMAGE}@${DIGEST} hashed to ${got_digest}" >&2
  exit 1
fi

amd64_digest=""
amd64_compressed=""
arm64_compressed=""
size_rows=""

IFS=',' read -r -a platforms <<< "$CHECK_PLATFORMS"
for platform in "${platforms[@]}"; do
  os="${platform%/*}"
  arch="${platform#*/}"
  plat_digest=$(jq -er \
    --arg os "$os" \
    --arg arch "$arch" \
    '[.manifests[]
      | select((.annotations["vnd.docker.reference.type"] // "") != "attestation-manifest")
      | select(.platform.os == $os and .platform.architecture == $arch)
      | .digest]
     | if length == 1 then .[0] else error("expected 1 manifest for \($os)/\($arch), found \(length)") end' \
    "$index_file")
  manifest_file="${tmp_dir}/manifest-${os}-${arch}.json"
  docker buildx imagetools inspect --raw "${IMAGE}@${plat_digest}" > "$manifest_file"
  compressed=$(jq -er '(.config.size // 0) + (([.layers[]?.size] | add) // 0)' "$manifest_file")
  size_rows="${size_rows}| Compressed size (${platform}) | $(format_size "$compressed") |"$'\n'
  if [ "$platform" = "linux/amd64" ]; then
    amd64_digest="$plat_digest"
    amd64_compressed="$compressed"
  elif [ "$platform" = "linux/arm64" ]; then
    arm64_compressed="$compressed"
  fi
done

if [ -z "$amd64_digest" ]; then
  echo "::error::CHECK_PLATFORMS must include linux/amd64 to run the API health check" >&2
  exit 1
fi

amd64_ref="${IMAGE}@${amd64_digest}"
docker pull --quiet --platform linux/amd64 "$amd64_ref" >/dev/null
amd64_size=$(docker image inspect --format '{{.Size}}' "$amd64_ref")

pg_password=$(rand_secret)
client_secret=$(rand_secret)
seal_key=$(rand_secret)

cat > "${tmp_dir}/jellyscale.conf" <<EOF
listen = 0.0.0.0:8420
database.host = ${pg_name}
database.port = 5432
database.name = postgres
database.user = postgres
database.tls = disable
publicAddress = http://127.0.0.1:9
identity.issuer = http://127.0.0.1:9
identity.clientId = jellyscale
identity.operatorGroup = operators
EOF
chmod 0644 "${tmp_dir}/jellyscale.conf"

# Keep random runtime secrets out of process arguments.
pg_env="${tmp_dir}/postgres.env"
api_env="${tmp_dir}/api.env"
printf 'POSTGRES_PASSWORD=%s\n' "$pg_password" > "$pg_env"
{
  printf 'JELLYSCALE_DATABASE_PASSWORD=%s\n' "$pg_password"
  printf 'JELLYSCALE_IDENTITY_CLIENT_SECRET=%s\n' "$client_secret"
  printf 'JELLYSCALE_IDENTITY_SEAL_KEY=%s\n' "$seal_key"
} > "$api_env"
chmod 0600 "$pg_env" "$api_env"

docker network create --label "$label" "$net_name" >/dev/null
docker run -d \
  --label "$label" \
  --name "$pg_name" \
  --network "$net_name" \
  --env-file "$pg_env" \
  "$POSTGRES" >/dev/null

pg_ready=false
for _ in $(seq 1 60); do
  if docker exec "$pg_name" pg_isready -h 127.0.0.1 -U postgres >/dev/null 2>&1; then
    pg_ready=true
    break
  fi
  status=$(docker inspect --format '{{.State.Status}}' "$pg_name" 2>/dev/null || echo "missing")
  if [ "$status" = "exited" ] || [ "$status" = "dead" ] || [ "$status" = "missing" ]; then
    dump_logs "$pg_name"
    echo "::error::Postgres container ended early with status '${status}'" >&2
    exit 1
  fi
  sleep 1
done
if [ "$pg_ready" != true ]; then
  dump_logs "$pg_name"
  echo "::error::Postgres did not become ready within 60s" >&2
  exit 1
fi

docker run -d \
  --label "$label" \
  --name "$api_name" \
  --network "$net_name" \
  --platform linux/amd64 \
  --pull never \
  --publish 127.0.0.1::8420 \
  --volume "${tmp_dir}/jellyscale.conf:/etc/jellyscale/jellyscale.conf:ro" \
  --env-file "$api_env" \
  "$amd64_ref" api --config /etc/jellyscale/jellyscale.conf >/dev/null

if ! port_line=$(docker port "$api_name" 8420/tcp 2>&1); then
  dump_logs "$api_name"
  echo "::error::Could not determine published port for api container: ${port_line}" >&2
  exit 1
fi
api_port=$(printf '%s\n' "$port_line" | head -n 1 | awk -F: '{print $NF}')
if [ -z "$api_port" ]; then
  dump_logs "$api_name"
  echo "::error::Could not determine published port for api container" >&2
  exit 1
fi

api_ready=false
for _ in $(seq 1 120); do
  if body=$(curl -fsS --max-time 5 "http://127.0.0.1:${api_port}/readyz" 2>/dev/null) && [ "$body" = "ok" ]; then
    api_ready=true
    break
  fi
  status=$(docker inspect --format '{{.State.Status}}' "$api_name" 2>/dev/null || echo "missing")
  if [ "$status" = "exited" ] || [ "$status" = "dead" ] || [ "$status" = "missing" ]; then
    dump_logs "$api_name"
    echo "::error::API container ended early with status '${status}'" >&2
    exit 1
  fi
  sleep 1
done
if [ "$api_ready" != true ]; then
  dump_logs "$api_name"
  echo "::error::GET /readyz did not return 200 ok within 120s" >&2
  exit 1
fi

api_body=$(curl -fsS --max-time 10 "http://127.0.0.1:${api_port}/api") || {
  dump_logs "$api_name"
  echo "::error::GET /api failed" >&2
  exit 1
}
service=$(printf '%s' "$api_body" | jq -r '.service // empty')
if [ "$service" != "jellyscale" ]; then
  dump_logs "$api_name"
  echo "::error::GET /api returned service '${service}', expected 'jellyscale'" >&2
  exit 1
fi

heading="Image smoke check and size"
if [ -n "$TAG" ]; then
  heading="${heading}: \`${IMAGE}:${TAG}\`"
fi

summary=$(cat <<EOF
### ${heading}

| Check | Result |
|---|---|
| Image index digest | \`${DIGEST}\` |
| Health check (\`GET /readyz\`) | PASS (HTTP 200, \`ok\`) |
| Identity check (\`GET /api\`) | PASS (HTTP 200, \`"service":"jellyscale"\`) |
${size_rows}| Image size (linux/amd64, Docker) | $(format_size "$amd64_size") |
EOF
)

printf '%s\n' "$summary"
if [ -n "${GITHUB_STEP_SUMMARY:-}" ]; then
  printf '%s\n\n' "$summary" >> "$GITHUB_STEP_SUMMARY"
fi
if [ -n "${GITHUB_OUTPUT:-}" ]; then
  {
    echo "amd64_compressed_bytes=${amd64_compressed}"
    echo "arm64_compressed_bytes=${arm64_compressed}"
    echo "amd64_size_bytes=${amd64_size}"
  } >> "$GITHUB_OUTPUT"
fi
