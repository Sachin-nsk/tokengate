#!/bin/sh
# Applies numbered migrations (NNNN_name.sql) once each, in order, and records them in
# tokengate.schema_migrations. Applied migrations are never edited; add a new file.
set -eu

DIR="${MIGRATIONS_DIR:-/migrations}"
ch() {
  clickhouse-client --host "${CH_HOST:-clickhouse}" --user "${CH_USER:-tokengate}" \
    --password "${CH_PASSWORD:-tokengate-dev}" "$@"
}

ch -q "CREATE DATABASE IF NOT EXISTS tokengate"
ch -q "CREATE TABLE IF NOT EXISTS tokengate.schema_migrations
       (version String, applied_at DateTime('UTC') DEFAULT now())
       ENGINE = MergeTree ORDER BY version"

for f in $(ls "$DIR"/[0-9][0-9][0-9][0-9]_*.sql | sort); do
  v=$(basename "$f" .sql)
  if [ "$(ch -q "SELECT count() FROM tokengate.schema_migrations WHERE version = '$v'")" = "0" ]; then
    echo "applying $v"
    ch --multiquery < "$f"
    ch -q "INSERT INTO tokengate.schema_migrations (version) VALUES ('$v')"
  fi
done
echo "migrations up to date"
