#!/usr/bin/env bash
# Run a command with BEACON_TEST_POSTGRES_URL naming a disposable PostgreSQL
# superuser on loopback. An existing value is used as it is; otherwise a
# throwaway container of the production PostgreSQL image's base is started
# and removed afterwards.
set -euo pipefail

if [[ -n "${BEACON_TEST_POSTGRES_URL:-}" ]]; then
    exec "$@"
fi

root=$(cd "$(dirname "$0")/.." && pwd)
image=$(sed -n 's/^FROM \(postgres:[^ ]*\).*/\1/p' "$root/Dockerfile.postgres" | head -n 1)
container=$(docker run --detach --rm --publish 127.0.0.1::5432 \
    --env POSTGRES_HOST_AUTH_METHOD=trust --tmpfs /var/lib/postgresql/data "$image")
trap 'docker rm --force "$container" > /dev/null' EXIT

for _ in $(seq 1 120); do
    # The entrypoint restarts the server once after initializing it.
    if docker exec "$container" psql --username postgres --host 127.0.0.1 --command 'SELECT 1' > /dev/null 2>&1; then
        port=$(docker port "$container" 5432/tcp | sed -n 's/^127\.0\.0\.1://p' | head -n 1)
        export BEACON_TEST_POSTGRES_URL="postgresql://postgres@127.0.0.1:$port/postgres"
        "$@"
        exit
    fi
    sleep 0.5
done
echo "The disposable PostgreSQL container did not become ready" >&2
docker logs "$container" >&2
exit 1
