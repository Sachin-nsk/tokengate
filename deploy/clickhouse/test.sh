#!/bin/sh
# Runs migrations and the schema tests against a throwaway ClickHouse container.
# Usage (from the repo root): sh deploy/clickhouse/test.sh
set -eu

IMAGE=clickhouse/clickhouse-server:26.10.12.13
NAME=tokengate-ch-test
DIR="$(cd "$(dirname "$0")" && pwd)"

docker rm -f "$NAME" >/dev/null 2>&1 || true
trap 'docker rm -f "$NAME" >/dev/null 2>&1 || true' EXIT
docker run -d --name "$NAME" \
  -e CLICKHOUSE_DB=tokengate -e CLICKHOUSE_USER=tokengate -e CLICKHOUSE_PASSWORD=tokengate-dev \
  -e CLICKHOUSE_DEFAULT_ACCESS_MANAGEMENT=1 \
  -v "$DIR:/migrations:ro" \
  -v "$DIR/config.d/kafka.xml:/etc/clickhouse-server/config.d/kafka.xml:ro" \
  -v "$DIR/users.d/tokengate.xml:/etc/clickhouse-server/users.d/tokengate.xml:ro" \
  "$IMAGE" >/dev/null

# The image's entrypoint runs a temporary server for initialisation and then restarts,
# so wait for several consecutive successful queries.
ok=0
for _ in $(seq 120); do
  if docker exec "$NAME" clickhouse-client --user tokengate --password tokengate-dev -q "SELECT 1" >/dev/null 2>&1; then
    ok=$((ok + 1)); [ "$ok" -ge 3 ] && break
  else
    ok=0
  fi
  sleep 1
done

docker exec -e CH_HOST=localhost "$NAME" sh /migrations/migrate.sh
docker exec "$NAME" sh -c "clickhouse-client --user tokengate --password tokengate-dev --multiquery < /migrations/tests/schema_test.sql"
